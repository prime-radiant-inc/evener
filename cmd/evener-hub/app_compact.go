package hub

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func isSessionUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return false
	}
	return wire.Code == appwire.CodeUnavailable && evenerErrorInfoFromData(wire.Data) == string(appwire.ErrorSessionUnavailable)
}

func compactThreadWithResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadCompactStartParams) error {
	_, err := relayWithResume(ctx, cfg, sources, params.Ref, "", "compact",
		func(source appsource.Source) (struct{}, error) {
			return struct{}{}, source.CompactThread(ctx, params)
		})
	return err
}

// clearThreadWithResume relays thread/clear to the owning source. A Clear keeps
// the ref and replaces the instance behind it, so once the instance this Clear
// names is gone, this Clear may be what replaced it. Only the daemon's journal
// can tell, and it answers whether or not the replacement can be cleared now.
//
// A Clear that the hub cannot check is refused rather than offered again: the
// person may have gone on by the time it would empty the session.
//
// A Clear whose answer was lost is offered once more here, because not every
// client offers one again. If that fails too, the first answer stands: the
// second failure says nothing about the first attempt.
func clearThreadWithResume(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
	resp, err := offerThreadClear(ctx, cfg, sources, params)
	if data, _ := typedWireErrorData(err); data.MutationOutcome == appwire.MutationOutcomeUnknown && data.RetryDisposition == appwire.RetryDispositionAutomatic {
		if again, againErr := offerThreadClear(ctx, cfg, sources, params); againErr == nil {
			return again, nil
		}
	}
	return resp, err
}

func offerThreadClear(ctx context.Context, cfg hubcore.WebConfig, sources *appsource.Registry, params appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
	return withSessionResume(ctx, cfg, sources, params.Ref, params.ClientMutationID, nil, func() (appwire.ThreadClearResponse, error) {
		source, err := sourceForThread(sources, params.Ref, "")
		if err != nil {
			return appwire.ThreadClearResponse{}, err
		}
		resp, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: params.Ref, IncludeTurns: false})
		if err != nil {
			return appwire.ThreadClearResponse{}, refusedBeforeSend(params.ClientMutationID, err)
		}
		instance := cmp.Or(resp.Thread.Evener.InstanceID, resp.Thread.ID)
		if instance == "" || instance == strings.TrimSpace(params.ExpectedInstanceID) {
			if err := threadActionRefusal(resp.Thread, "clear", params.ClientMutationID); err != nil {
				return appwire.ThreadClearResponse{}, err
			}
			if err := checkProjectDaemonControl(ctx, source, params.Ref); err != nil {
				return appwire.ThreadClearResponse{}, refusedBeforeSend(params.ClientMutationID, err)
			}
		}
		return source.ClearThread(ctx, params)
	})
}

// ensureThreadActionAvailable refuses an action the thread does not advertise.
// clientMutationID names the mutation that asks for it, or is empty.
func ensureThreadActionAvailable(ctx context.Context, source appsource.Source, ref, clientMutationID, action string) error {
	resp, err := source.ReadThread(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: false})
	if err != nil {
		return uncheckedError{err}
	}
	return threadActionRefusal(resp.Thread, action, clientMutationID)
}

// threadActionRefusal is why thread cannot take action now, or nil. Nothing ran
// yet, so the refusal of a named mutation says that it was not accepted: a
// client keeps its later work behind one it hears nothing certain about. A
// closed session is the exception that passes by itself, because its daemon is
// exiting and the next offer resumes the session.
func threadActionRefusal(thread appwire.Thread, action, clientMutationID string) error {
	if threadActionAvailable(thread.Evener.Capabilities, action) {
		return nil
	}
	refusal := appwire.Unavailable(action + " is not available for this session")
	if clientMutationID == "" {
		return refusal
	}
	disposition := appwire.RetryDispositionNone
	if thread.Status.Type == appwire.ThreadStatusClosed {
		disposition = appwire.RetryDispositionAutomatic
	} else if reason := clearBlockedReason(thread); action == "clear" && reason != "" {
		// The daemon refuses the same Clear with this answer.
		return appwire.MutationNotAccepted(clientMutationID, reason)
	}
	refusal, _ = refusal.WithMutation(clientMutationID, appwire.MutationOutcomeNotAccepted, disposition)
	return refusal
}

// clearBlockedReason is the unfinished work of thread that keeps it from being
// cleared, or empty.
func clearBlockedReason(thread appwire.Thread) string {
	state := thread.Evener
	return appwire.ClearBlockedReason(
		thread.Status.Type == appwire.ThreadStatusActive || strings.TrimSpace(state.ActiveTurnID) != "",
		state.Queue.Depth > 0 || len(state.PendingMutations) > 0,
		state.PendingQuestion != nil || len(state.PendingEscalations) > 0,
	)
}

func threadActionAvailable(caps appwire.ThreadCapabilities, action string) bool {
	switch action {
	case "send":
		return caps.Send
	case "steer":
		return caps.Steer
	case "interrupt":
		return caps.Interrupt
	case "compact":
		return caps.Compact
	case "clear":
		return caps.Clear
	case "fork":
		return caps.ForkFromTurn
	case "shutdown":
		return caps.Shutdown
	case "model":
		return caps.ChangeModel
	case "vision-model":
		return caps.ChangeVisionModel
	case "rename":
		return caps.Rename
	case "queue":
		return caps.Queue
	case "goal":
		return caps.Goal
	case "shared-notes":
		return caps.SharedNotes
	default:
		return false
	}
}
