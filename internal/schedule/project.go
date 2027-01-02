package schedule

import (
	"context"
	"errors"
	"slices"

	"primeradiant.com/evener/appwire"
)

type projectKey struct{}

var (
	errProjectUnknown  = errors.New("schedule target project is unavailable")
	errProjectMismatch = errors.New("schedule target is outside the authorized project")
)

// WithProject restricts a single service call to the caller's current project.
func WithProject(ctx context.Context, project appwire.SessionCallerScope) context.Context {
	return context.WithValue(ctx, projectKey{}, &project)
}

func callerProject(ctx context.Context) *appwire.SessionCallerScope {
	project, _ := ctx.Value(projectKey{}).(*appwire.SessionCallerScope)
	return project
}

func validProject(p appwire.SessionCallerScope) bool {
	if p.Repository != "" {
		return p.Host == "" && p.Directory == ""
	}
	return p.Host != "" && p.Directory != ""
}

func (l *Loop) checkProject(ctx context.Context, project *appwire.SessionCallerScope, ref, cwd string) error {
	if project == nil {
		return nil
	}
	if l == nil || l.adapter == nil || (ref == "" && cwd == "") || !validProject(*project) {
		return errProjectUnknown
	}
	checkCtx, cancel := l.adapterCallContext(ctx)
	defer cancel()
	actual, manager, err := l.adapter.TargetProject(checkCtx, ref, cwd)
	switch {
	case errors.Is(err, ErrTargetMissing):
		return ErrTargetMissing
	case manager:
		return errProjectMismatch
	case err != nil || !validProject(actual):
		return errProjectUnknown
	case actual != *project:
		return errProjectMismatch
	}
	return nil
}

// A sticky job authorizes both its binding and its fallback launch. Only a
// confirmed deletion lets the scheduler replace a saved session.
func (l *Loop) checkTarget(ctx context.Context, def Definition, ref string) error {
	if def.Session == SessionSticky || def.Session == SessionFresh {
		if err := l.checkProject(ctx, def.Project, "", def.CWD); err != nil || ref == "" {
			return err
		}
	}
	return l.checkProject(ctx, def.Project, ref, "")
}

// The state loaded by a read belongs to that call. Filter it before building
// summaries or taking a page. A mutation must instead leave all work intact
// if the caller cannot account for every affected target.
func (l *Loop) authorizeJob(ctx context.Context, def Definition, js *JobState, mutate bool) error {
	project := callerProject(ctx)
	if project == nil {
		return nil
	}
	if def.Project != nil && *def.Project != *project {
		return ErrNotFound
	}
	def.Project = project
	var binding string
	if js != nil {
		binding = js.TargetSession
	}
	ref, sticky := resolveDispatchTarget(def.Session, binding)
	err := l.checkTarget(ctx, def, ref)
	if err != nil && (!sticky || !errors.Is(err, ErrTargetMissing)) {
		return ErrNotFound
	}
	if js == nil {
		return nil
	}
	hidden := func(saved *appwire.SessionCallerScope, ref, cwd string) bool {
		return saved != nil && *saved != *project || l.checkProject(ctx, project, ref, cwd) != nil
	}
	hidePending := func(p *PendingAttempt) bool {
		if hidden(p.Project, p.Ref, p.CWD) {
			return true
		}
		if p.Ref != "" || p.StartMutationID == "" {
			return false
		}
		launch, _, err := l.adapter.LookupLaunch(p.StartMutationID)
		return err != nil || (launch.Ref != "" && l.checkProject(ctx, project, launch.Ref, "") != nil)
	}
	if run := js.ActiveRun; run != nil && hidden(run.Project, run.Ref, run.CWD) {
		if mutate {
			return ErrNotFound
		}
		js.ActiveRun = nil
	}
	if p := js.Pending; p != nil && hidePending(p) {
		if mutate {
			return ErrNotFound
		}
		js.Pending = nil
	}
	if mutate {
		return nil
	}
	if !sticky || err != nil {
		js.TargetSession = ""
	}
	count := len(js.Runs)
	js.Runs = slices.DeleteFunc(js.Runs, func(r Run) bool { return hidden(r.Project, r.Ref, r.CWD) })
	js.Notices = slices.DeleteFunc(js.Notices, func(n Notice) bool { return hidden(n.Project, n.Ref, n.CWD) })
	if len(js.Runs) != count || js.FailStreak > len(js.Runs) {
		// The count describes history. The pause controls the current job.
		js.FailStreak = 0
	}
	return nil
}
