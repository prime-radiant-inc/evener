package hub

import (
	"context"
	"errors"
	"strings"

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
	if entry, ok := savedEntryForRead(ctx, cfg, coldReadParams(params)); ok {
		var receipts []appwire.MutationReceipt
		var err error
		if entry.StateDir != "" {
			receipts, err = acpbridge.ReadMutationStatus(entry.StateDir, entry.Meta, params.ClientMutationIDs)
		}
		if err == nil && receipts == nil {
			receipts, err = agent.ReadPersistedClientMutationStatus(entry.StateDir, entry.Meta.ID, params.ClientMutationIDs)
		}
		if err != nil {
			return appwire.MutationStatusResponse{}, appwire.InternalError("read persisted mutation status: " + err.Error())
		}
		if receipts == nil {
			receipts = []appwire.MutationReceipt{}
		}
		return appwire.MutationStatusResponse{Receipts: receipts}, nil
	}
	return appwire.MutationStatusResponse{}, srcErr
}

// coldReadParams names the session whose persisted journal answers this query.
// An explicit ThreadID names it, because a ref can outlive the session it was
// minted for: Clear keeps the client's workspace ref while the replacement
// session gets a new ID, so the ref's own thread ID is then the pre-Clear
// session. The ref still routed the call; it is kept only for the source gate
// that lets the saved-journal index answer, and that index is this hub's own.
// Rewriting the ref here is what overrides localPastThreadID's ref-over-threadId
// precedence (app_threadread.go), which every other cold read still follows.
func coldReadParams(params appwire.MutationStatusParams) appwire.ThreadReadParams {
	readParams := appwire.ThreadReadParams{Ref: params.Ref, ThreadID: params.ThreadID}
	if threadID := strings.TrimSpace(params.ThreadID); threadID != "" {
		if ref, err := appwire.ParseRef(params.Ref); err == nil && ref.SourceID == appwire.LocalSourceID {
			readParams.Ref = appwire.LocalRef(threadID).String()
		}
	}
	return readParams
}
