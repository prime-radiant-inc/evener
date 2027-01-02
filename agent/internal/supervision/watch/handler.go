package watch

import (
	"context"
	"errors"
	"fmt"
)

// ErrHubUnavailable is returned when an ordinary session receives a hub watch selector.
var ErrHubUnavailable = errors.New("invalid_request: a hub watch needs a Manager with hub-enabled job_watch; `hub` is unavailable here. " +
	`Hand roster monitoring to a Manager, or omit hub and watch an observable source (for one running shell job: job_watch(operation="create", source="<job_id>", progress_interval_ms=120000))`)

// RejectHubArgs refuses Manager-only hub selectors before schema repair can drop
// them and leave an ordinary session with a terse missing-source error.
func RejectHubArgs(args map[string]any) error {
	if _, ok := args["hub"]; !ok {
		return nil
	}
	return ErrHubUnavailable
}

// Host supplies lock-free watch operations to ExecTool.
// Implementations own their own locking.
type Host interface {
	CreateLocal(req Request) (Result, error)
	CreateStable(ctx context.Context, source Source, req Request) (Result, error)
	Clear(watchID string) (Result, error)
	List() ListResult
	Inspect(watchID string) InspectResult
}

// ExecTool parses, validates, dispatches, and formats one job_watch tool call.
func ExecTool(ctx context.Context, host Host, args map[string]any, resultTool string, turnEndsProcess bool, maxChars int) (any, error) {
	a, err := Parse(args)
	if err != nil {
		return "", err
	}
	a.ResultTool = resultTool
	a.NoResultTool = resultTool == ""
	if a.Operation == "create" && IsTimer(a) && turnEndsProcess {
		return "", fmt.Errorf("invalid_request: timers need a session that outlives the turn. No timer was armed. Hand off the requested timing and purpose through %s (next=\"send_and_end_turn\", content, plus schema-valid output when required) so a persistent session can arm the timer", resultTool)
	}
	var res Result
	switch a.Operation {
	case "create":
		var source Source
		source, err = NormalizeSource(a.Source)
		if err != nil {
			return "", err
		}
		if source.Kind == ParentSession || source.Kind == Delegate {
			res, err = host.CreateStable(ctx, source, a)
			break
		}
		a.Source = source.Public
		a.Target = source.Internal
		res, err = host.CreateLocal(a)
	case "clear":
		res, err = host.Clear(a.WatchID)
	case "list":
		return MarshalListResult(host.List(), maxChars)
	case "inspect":
		return MarshalInspectResult(host.Inspect(a.WatchID), maxChars)
	}
	if err != nil {
		return "", err
	}
	return MarshalResult(res, maxChars)
}
