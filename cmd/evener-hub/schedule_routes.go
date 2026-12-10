package hub

import (
	"context"
	"errors"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/schedule"
)

// registerScheduleHandlers registers the five hub schedule RPC routes over the
// shared hubSchedules service. Both these routes and the session-tools Schedule
// arm call the same service instance (spec §11.2).
func registerScheduleHandlers(server *appserver.Server, schedules *hubSchedules) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHubScheduleList, func(ctx context.Context, _ appwire.EmptyParams) (appwire.ScheduleListResponse, error) {
		if err := refuseRemoteOrigin(ctx, "manage this hub's schedules"); err != nil {
			return appwire.ScheduleListResponse{}, err
		}
		return handleScheduleList(ctx, schedules)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHubScheduleRuns, func(ctx context.Context, params appwire.ScheduleRunsParams) (appwire.ScheduleRunsResponse, error) {
		if err := refuseRemoteOrigin(ctx, "manage this hub's schedules"); err != nil {
			return appwire.ScheduleRunsResponse{}, err
		}
		return handleScheduleRuns(ctx, schedules, params.ID, params.Limit, params.Offset)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHubScheduleSetEnabled, func(ctx context.Context, params appwire.ScheduleSetEnabledParams) (appwire.EmptyResponse, error) {
		if err := refuseRemoteOrigin(ctx, "manage this hub's schedules"); err != nil {
			return appwire.EmptyResponse{}, err
		}
		svc, err := requireScheduleService(schedules)
		if err != nil {
			return appwire.EmptyResponse{}, err
		}
		if err := svc.SetEnabled(ctx, params.ID, params.Enabled); err != nil {
			return appwire.EmptyResponse{}, scheduleWireError(err)
		}
		return appwire.EmptyResponse{}, nil
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHubScheduleRunNow, func(ctx context.Context, params appwire.ScheduleRunNowParams) (appwire.ScheduleRunNowResponse, error) {
		if err := refuseRemoteOrigin(ctx, "manage this hub's schedules"); err != nil {
			return appwire.ScheduleRunNowResponse{}, err
		}
		run, err := handleScheduleRunNow(ctx, schedules, params.ID)
		if err != nil {
			return appwire.ScheduleRunNowResponse{}, err
		}
		return appwire.ScheduleRunNowResponse{Run: run}, nil
	})
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHubScheduleDelete, func(ctx context.Context, params appwire.ScheduleDeleteParams) (appwire.EmptyResponse, error) {
		if err := refuseRemoteOrigin(ctx, "manage this hub's schedules"); err != nil {
			return appwire.EmptyResponse{}, err
		}
		svc, err := requireScheduleService(schedules)
		if err != nil {
			return appwire.EmptyResponse{}, err
		}
		if err := svc.Delete(ctx, params.ID); err != nil {
			return appwire.EmptyResponse{}, scheduleWireError(err)
		}
		return appwire.EmptyResponse{}, nil
	})
}

// handleScheduleArm dispatches the Manager session-tools Schedule arm to the
// same internal/schedule.Service that backs the five hub RPC routes (spec §11.2).
func handleScheduleArm(ctx context.Context, schedules *hubSchedules, caller appwire.ManagerView, req appwire.ScheduleRequest) (appwire.ScheduleResponse, error) {
	resp := appwire.ScheduleResponse{Action: req.Action}
	svc, err := requireScheduleService(schedules)
	if err != nil {
		return appwire.ScheduleResponse{}, err
	}

	switch req.Action {
	case appwire.ScheduleActionList:
		listed, err := handleScheduleList(ctx, schedules)
		if err != nil {
			return appwire.ScheduleResponse{}, err
		}
		resp.List = &listed
		return resp, nil

	case appwire.ScheduleActionGet:
		view, err := svc.Get(ctx, req.ID)
		if err != nil {
			return appwire.ScheduleResponse{}, scheduleWireError(err)
		}
		wireView := wireScheduleJobView(view)
		resp.Job = &wireView
		return resp, nil

	case appwire.ScheduleActionCreate:
		if req.Job == nil {
			return appwire.ScheduleResponse{}, appwire.InvalidParams("job is required")
		}
		createdBy := "user"
		if ref := strings.TrimSpace(caller.Ref); ref != "" {
			createdBy = "model:" + ref
		}
		res, err := svc.Create(ctx, scheduleJobInputFromWire(*req.Job, createdBy))
		if err != nil {
			return appwire.ScheduleResponse{}, scheduleWireError(err)
		}
		resp.Created = &appwire.ScheduleCreateResult{
			Job:     wireScheduleJobView(res.Job),
			Outcome: res.Outcome,
		}
		return resp, nil

	case appwire.ScheduleActionUpdate:
		if req.Job == nil {
			return appwire.ScheduleResponse{}, appwire.InvalidParams("job is required")
		}
		createdBy := "user"
		if ref := strings.TrimSpace(caller.Ref); ref != "" {
			createdBy = "model:" + ref
		}
		if err := svc.Update(ctx, req.ID, scheduleJobInputFromWire(*req.Job, createdBy)); err != nil {
			return appwire.ScheduleResponse{}, scheduleWireError(err)
		}
		resp.Updated = true
		return resp, nil

	case appwire.ScheduleActionDelete:
		if err := svc.Delete(ctx, req.ID); err != nil {
			return appwire.ScheduleResponse{}, scheduleWireError(err)
		}
		resp.Deleted = true
		return resp, nil

	case appwire.ScheduleActionRunNow:
		run, err := handleScheduleRunNow(ctx, schedules, req.ID)
		if err != nil {
			return appwire.ScheduleResponse{}, err
		}
		resp.Run = &run
		return resp, nil

	case appwire.ScheduleActionRuns:
		runs, err := handleScheduleRuns(ctx, schedules, req.ID, req.Limit, req.Offset)
		if err != nil {
			return appwire.ScheduleResponse{}, err
		}
		resp.Runs = &runs
		return resp, nil

	default:
		return appwire.ScheduleResponse{}, appwire.InvalidParams("unknown schedule action")
	}
}

func handleScheduleList(ctx context.Context, schedules *hubSchedules) (appwire.ScheduleListResponse, error) {
	svc, err := requireScheduleService(schedules)
	if err != nil {
		return appwire.ScheduleListResponse{}, err
	}
	views, warnings, err := svc.ListWithWarnings(ctx)
	if err != nil {
		return appwire.ScheduleListResponse{}, scheduleWireError(err)
	}
	jobs := make([]appwire.ScheduleJobView, 0, len(views))
	for _, view := range views {
		jobs = append(jobs, wireScheduleJobView(view))
	}
	return appwire.ScheduleListResponse{
		Jobs:         jobs,
		Warnings:     warnings,
		SchedulesDir: schedules.dir,
	}, nil
}

func handleScheduleRuns(ctx context.Context, schedules *hubSchedules, id string, limit, offset int) (appwire.ScheduleRunsResponse, error) {
	svc, err := requireScheduleService(schedules)
	if err != nil {
		return appwire.ScheduleRunsResponse{}, err
	}
	runs, err := svc.Runs(ctx, id, limit, offset)
	if err != nil {
		return appwire.ScheduleRunsResponse{}, scheduleWireError(err)
	}
	wireRuns := make([]appwire.ScheduleRun, 0, len(runs))
	for _, run := range runs {
		wireRuns = append(wireRuns, wireScheduleRun(run))
	}
	return appwire.ScheduleRunsResponse{Runs: wireRuns}, nil
}

func handleScheduleRunNow(ctx context.Context, schedules *hubSchedules, id string) (appwire.ScheduleRun, error) {
	svc, err := requireScheduleService(schedules)
	if err != nil {
		return appwire.ScheduleRun{}, err
	}
	run, err := svc.RunNow(ctx, id)
	if err != nil {
		return appwire.ScheduleRun{}, scheduleWireError(err)
	}
	return wireScheduleRun(run), nil
}

func requireScheduleService(schedules *hubSchedules) (*schedule.Service, error) {
	if schedules == nil || schedules.service == nil {
		return nil, appwire.Unavailable("schedule service is not configured")
	}
	return schedules.service, nil
}

func scheduleWireError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	switch {
	case errors.Is(err, schedule.ErrActiveRun):
		return appwire.WireError{
			Code:    appwire.CodeConflict,
			Message: err.Error(),
			Data: appwire.ErrorData{
				EvenerErrorInfo: appwire.ErrorConflict,
				Cause:           schedule.ReasonActiveRun,
			},
		}
	case errors.Is(err, schedule.ErrTargetBusy):
		return appwire.WireError{
			Code:    appwire.CodeConflict,
			Message: err.Error(),
			Data: appwire.ErrorData{
				EvenerErrorInfo: appwire.ErrorConflict,
				Cause:           schedule.ReasonTargetBusy,
			},
		}
	case errors.Is(err, schedule.ErrTargetMissing):
		return appwire.WireError{
			Code:    appwire.CodeUnavailable,
			Message: err.Error(),
			Data: appwire.ErrorData{
				EvenerErrorInfo: appwire.ErrorResourceNotFound,
				Cause:           schedule.ReasonTargetMissing,
			},
		}
	case errors.Is(err, schedule.ErrNotFound):
		return appwire.ResourceNotFound(err.Error())
	case errors.Is(err, schedule.ErrValidation), errors.Is(err, schedule.ErrDuplicateDeclarationKey):
		return appwire.InvalidParams(err.Error())
	case errors.Is(err, schedule.ErrReadOnly):
		return appwire.Unavailable(err.Error())
	case errors.Is(err, schedule.ErrLaunchRejected):
		if wire, ok := errors.AsType[appwire.WireError](err); ok {
			return wire
		}
		return appwire.Unavailable(err.Error())
	case errors.Is(err, schedule.ErrMutationRejected):
		if wire, ok := errors.AsType[appwire.WireError](err); ok {
			return wire
		}
		return appwire.Conflict(err.Error())
	default:
		if wire, ok := errors.AsType[appwire.WireError](err); ok {
			return wire
		}
		return appwire.InternalError(err.Error())
	}
}

func scheduleJobInputFromWire(in appwire.ScheduleJobInput, createdBy string) schedule.JobInput {
	return schedule.JobInput{
		Name:           in.Name,
		DeclarationKey: in.DeclarationKey,
		Cron:           in.Cron,
		Timezone:       in.Timezone,
		Session:        in.Session,
		Model:          in.Model,
		Effort:         in.Effort,
		CWD:            in.CWD,
		Prompt:         in.Prompt,
		Sandbox:        in.Sandbox,
		Grace:          in.Grace,
		MaxRun:         in.MaxRun,
		KeepRuns:       in.KeepRuns,
		Enabled:        in.Enabled,
		CreatedBy:      createdBy,
	}
}

func wireScheduleJobView(view schedule.JobView) appwire.ScheduleJobView {
	def := view.Definition
	next := make([]string, 0, len(view.NextOccurrences))
	for _, ts := range view.NextOccurrences {
		next = append(next, schedule.FormatUTCTime(ts))
	}
	out := appwire.ScheduleJobView{
		ID:              def.ID,
		Name:            def.Name,
		Enabled:         def.Enabled,
		Cron:            def.Cron,
		Timezone:        def.Timezone,
		Session:         def.Session,
		Model:           def.Model,
		Effort:          def.Effort,
		CWD:             def.CWD,
		Prompt:          def.Prompt,
		Sandbox:         def.Sandbox,
		Grace:           schedule.FormatDuration(def.Grace),
		MaxRun:          schedule.FormatDuration(def.MaxRun),
		KeepRuns:        def.KeepRuns,
		DeclarationKey:  def.DeclarationKey,
		CreatedBy:       def.CreatedBy,
		CreatedAt:       schedule.FormatUTCTime(def.CreatedAt),
		ContentHash:     view.ContentHash,
		NextOccurrences: next,
		TargetSession:   view.TargetSession,
		FailStreak:      view.FailStreak,
		PausedBy:        view.PausedBy,
		RepairError:     view.RepairError,
	}
	if view.ActiveRun != nil {
		ar := wireScheduleRun(*view.ActiveRun)
		out.ActiveRun = &ar
	}
	if view.LastRun != nil {
		lr := wireScheduleRun(*view.LastRun)
		out.LastRun = &lr
	}
	return out
}

func wireScheduleRun(run schedule.Run) appwire.ScheduleRun {
	return appwire.ScheduleRun{
		RunID:           run.RunID,
		Slot:            schedule.FormatUTCTime(run.Slot),
		Manual:          run.Manual,
		CollapsedCount:  run.CollapsedCount,
		Status:          run.Status,
		Reason:          run.Reason,
		SessionID:       run.SessionID,
		InstanceID:      run.InstanceID,
		Ref:             run.Ref,
		TurnID:          run.TurnID,
		Attempt:         run.Attempt,
		TargetRecreated: run.TargetRecreated,
		StartedAt:       schedule.FormatUTCTime(run.StartedAt),
		EndedAt:         schedule.FormatUTCTime(run.EndedAt),
		Error:           run.Error,
	}
}
