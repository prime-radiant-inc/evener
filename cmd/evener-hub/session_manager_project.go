package hub

import (
	"context"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// A membership check compares both sessions against one navigation build.
// A child's location names its root's project, so read its own recorded
// identity instead. Only project rows supply cross-host repository evidence.
type managerProjects struct {
	projection   navigationProjection
	past         *hubcore.RootIndex
	repositories map[string]string
}

func (o *sessionOperations) managerProjects(ctx context.Context) (managerProjects, error) {
	p, err := o.projectSnapshot(ctx)
	if err != nil {
		return managerProjects{}, err
	}
	projects := managerProjects{projection: p, repositories: make(map[string]string)}
	if o.cfg.Past != nil {
		projects.past = o.cfg.Past.RootIndex()
	}
	for repository, members := range hubcore.BuildRepositoryIndex(navigationProjectBuckets(p.inputs.Tree).all()) {
		for _, member := range members {
			projects.repositories[projectFavoriteKey(member.Source, member.Key)] = repository
		}
	}
	return projects, nil
}

func (p managerProjects) scope(host, key string) (appwire.SessionCallerScope, error) {
	if key == "" || key == "no-project" {
		return appwire.SessionCallerScope{}, appwire.SessionUnavailable("project not confirmed")
	}
	if repo := p.repositories[projectFavoriteKey(hubcore.NormalizeDecisionSource(host), key)]; repo != "" {
		return appwire.SessionCallerScope{Repository: repo}, nil
	}
	return appwire.SessionCallerScope{Directory: key, Host: host}, nil
}

func (p managerProjects) session(raw string) (appwire.SessionCallerScope, bool, error) {
	ref, err := appwire.ParseRef(raw)
	location, session := raw, ref
	if holder, ok := p.projection.clearHolders[raw]; ok {
		location, session = holder.workspace, holder.session
	}
	row := p.projection.locations[location].Session
	if err != nil || p.projection.sourceOffline(ref.SourceID) {
		return appwire.SessionCallerScope{}, false, appwire.SessionUnavailable("session project not confirmed")
	}
	id := session.String()
	if ref.SourceID == appwire.LocalSourceID {
		id = session.ThreadID
		// The saved journal can already answer for a workspace while navigation
		// still shows its predecessor. Wait for the corresponding project row.
		if p.past != nil {
			if current := p.past.CurrentSession(ref.ThreadID); current != ref.ThreadID && current != id {
				return appwire.SessionCallerScope{}, false, appwire.SessionUnavailable("replacement project not confirmed")
			}
		}
	}
	if row == nil && !p.projection.inputs.OrdinarySubagents[id] {
		return appwire.SessionCallerScope{}, false, appwire.SessionUnavailable("session role not confirmed")
	}
	scope, err := p.scope(ref.SourceID, p.projection.inputs.SessionProjects[id].ID)
	return scope, row != nil && row.Manager, err
}

func (o *sessionOperations) sessionProject(ctx context.Context, ref string) (appwire.SessionCallerScope, bool, error) {
	if err := deletionFenceError(o.cfg, ref, "", ""); err != nil {
		return appwire.SessionCallerScope{}, false, err
	}
	projects, err := o.managerProjects(ctx)
	if err != nil {
		return appwire.SessionCallerScope{}, false, err
	}
	return projects.session(ref)
}

func (o *sessionOperations) managerProject(ctx context.Context, caller appwire.ManagerView) (appwire.SessionCallerScope, error) {
	scope, _, err := o.sessionProject(ctx, caller.Ref)
	return scope, err
}

func (o *sessionOperations) launchProject(ctx context.Context, cwd string) (appwire.SessionCallerScope, error) {
	workingDir, err := hubCanonicalizeDir(cwd)
	if err != nil {
		return appwire.SessionCallerScope{}, err
	}
	project, err := threadProjectResolver(o.cfg)(workingDir)
	if err != nil {
		return appwire.SessionCallerScope{}, err
	}
	projects, err := o.managerProjects(ctx)
	if err != nil {
		return appwire.SessionCallerScope{}, err
	}
	return projects.scope(appwire.LocalSourceID, project.ID)
}

func (o *sessionOperations) managerTargets(ctx context.Context, caller appwire.ManagerView) func(string) bool {
	check, err := o.managerTargetFilter(ctx, caller)
	if err != nil {
		return func(string) bool { return false }
	}
	return func(ref string) bool {
		allowed, _ := check(ref)
		return allowed
	}
}

// A missing role or project in a partial snapshot is not a confirmed exclusion.
func (o *sessionOperations) managerTargetFilter(ctx context.Context, caller appwire.ManagerView) (func(string) (bool, error), error) {
	if !caller.ProjectManager {
		return func(string) (bool, error) { return caller.Manager, nil }, nil
	}
	projects, err := o.managerProjects(ctx)
	if err != nil {
		return nil, err
	}
	return projects.targetFilter(caller), nil
}

func (p managerProjects) targetFilter(caller appwire.ManagerView) func(string) (bool, error) {
	own, _, ownErr := p.session(caller.Ref)
	return func(ref string) (bool, error) {
		if ownErr != nil {
			return false, ownErr
		}
		target, manager, err := p.session(ref)
		return err == nil && !manager && own == target, err
	}
}

// The addressed ref must pass ordinary admission. Only deletion of that
// workspace also needs the saved sessions hidden behind its current holder.
func (o *sessionOperations) projectOperationTargets(ctx context.Context, caller appwire.ManagerView, request appwire.SessionOperationRequest) (func(string) bool, error) {
	p, err := o.managerProjects(ctx)
	if err != nil {
		return nil, projectTargetRefusal(request)
	}
	check := p.targetFilter(caller)
	allowed := func(ref string) bool {
		ok, _ := check(ref)
		return ok
	}
	if err := checkProjectOperation(allowed, request); err != nil {
		return nil, err
	}
	if request.Control == nil || request.Control.Action != "delete" || p.past == nil {
		return allowed, nil
	}
	holder, ok := p.projection.clearHolders[request.Control.Delete.Ref]
	if !ok || holder.session.SourceID != appwire.LocalSourceID {
		return allowed, nil
	}
	workspace, _, err := p.session(holder.workspace)
	return func(raw string) bool {
		ref, parseErr := appwire.ParseRef(raw)
		if parseErr != nil || ref.SourceID != appwire.LocalSourceID || ref == holder.session || p.past.CurrentSession(ref.ThreadID) != holder.session.ThreadID {
			return allowed(raw)
		}
		saved, ok := o.cfg.Past.Lookup(ref.ThreadID)
		row := saved.Row()
		if !ok || row.Manager || row.ProjectManager || row.IsSubagent || (raw != holder.workspace && row.WorkspaceRef != holder.workspace) {
			return false
		}
		target, scopeErr := p.scope(ref.SourceID, p.projection.inputs.SessionProjects[ref.ThreadID].ID)
		return err == nil && scopeErr == nil && workspace == target
	}, nil
}

// Only a deletion fence or the owner's typed metadata refusal proves that a
// target missing from navigation is gone.
func (o *sessionOperations) ownerConfirmsDeletion(ctx context.Context, ref string) bool {
	parsed, err := appwire.ParseRef(ref)
	if err != nil || parsed.SourceID == appwire.LocalSourceID {
		return isTargetDeletedError(deletionFenceError(o.cfg, ref, "", ""))
	}
	source, err := sourceForThreadWithDeletionFence(ctx, o.cfg, o.sources, ref, "")
	if err != nil {
		return isTargetDeletedError(err)
	}
	reader, ok := source.(appsource.ThreadMetadataReadSource)
	if !ok {
		return false
	}
	_, err = reader.ReadThreadMetadata(ctx, ref)
	return isTargetDeletedError(err)
}

func (o *sessionOperations) checkManagerTarget(ctx context.Context, caller appwire.ManagerView, ref string) error {
	if caller.ProjectManager && !o.managerTargets(ctx, caller)(ref) {
		return appwire.InvalidRequest("target is not a confirmed ordinary session in this project")
	}
	return nil
}

// The shared action handlers can resolve additional owners after admission.
// Keep those checks on the same snapshot as the addressed session.
type projectTargetsKey struct{}

func projectTargets(ctx context.Context) func(string) bool {
	allowed, _ := ctx.Value(projectTargetsKey{}).(func(string) bool)
	return allowed
}

// The owning host may name its own sessions as local, even when the
// controller addresses that host through a source-qualified reference.
func managerOwnerRef(addressed, owner string) string {
	target, err := appwire.ParseRef(addressed)
	if err != nil {
		return ""
	}
	ref, err := appwire.ParseRef(owner)
	if err != nil || ref.SourceID != appwire.LocalSourceID && ref.SourceID != target.SourceID {
		return ""
	}
	ref.SourceID = target.SourceID
	return ref.String()
}

func managerJobAllowed(allowed func(string) bool, addressed string, job appwire.JobActivityJob) bool {
	// A forwarded job's journal and runner can belong to different sessions.
	return allowed(managerOwnerRef(addressed, job.OwnerRef)) &&
		allowed(managerOwnerRef(addressed, appwire.LocalRef(job.OwnerSessionID).String()))
}

func (o *sessionOperations) managerJob(ctx context.Context, params appwire.JobsGetParams) (appwire.JobsGetResponse, error) {
	job, err := hubJobsGet(ctx, o.cfg, o.sources, params)
	if err != nil {
		return appwire.JobsGetResponse{}, err
	}
	if allowed := projectTargets(ctx); allowed != nil && (job.Data.JobID != params.JobID || !managerJobAllowed(allowed, params.Ref, job.Data)) {
		return appwire.JobsGetResponse{}, appwire.InvalidRequest("job owner is not confirmed in this project")
	}
	return job, nil
}

// Check the closed operation union before dispatch.
func checkProjectOperation(allowed func(string) bool, r appwire.SessionOperationRequest) error {
	var ref, id string
	switch {
	case r.Create != nil:
		return appwire.InvalidRequest("only a Global Manager can launch a hub worker")
	case r.Read != nil:
		ref, id = r.Read.Ref, r.Read.ThreadID
	case r.Turns != nil:
		ref = r.Turns.Ref
	case r.Fetch != nil:
		ref = r.Fetch.Ref
	case r.Activity != nil:
		ref = r.Activity.Ref
	case r.Tasks != nil:
		ref = r.Tasks.Ref
	case r.Job != nil:
		ref = r.Job.Ref
	case r.JobOutput != nil:
		ref = r.JobOutput.Ref
	case r.Start != nil:
		ref, id = r.Start.Ref, r.Start.ThreadID
	case r.Queue != nil:
		ref = r.Queue.Ref
	case r.Steer != nil:
		ref, id = r.Steer.Ref, r.Steer.ThreadID
	case r.Control != nil && r.Control.Seen != nil:
		for _, mark := range r.Control.Seen.Sessions {
			if !allowed(mark.Ref) {
				return appwire.InvalidRequest("all sessions must be ordinary sessions in this project")
			}
		}
		return nil
	case r.Control != nil:
		ref, id = managerControlTarget(*r.Control)
	case r.Stop != nil:
		ref, id = managerStopTarget(*r.Stop)
	}
	if ref != "" && id != "" {
		parsed, err := appwire.ParseRef(ref)
		if err != nil || parsed.ThreadID != id {
			return appwire.InvalidRequest("session selectors disagree")
		}
	}
	if !allowed(canonicalTurnsListRef(ref, id)) {
		return projectTargetRefusal(r)
	}
	return nil
}

func projectTargetRefusal(r appwire.SessionOperationRequest) error {
	const message = "target is not a confirmed ordinary session in this project"
	// Completion watches read both an answer verdict and a fresh history cut.
	// Membership may recover before the next check, so distinguish refusal
	// here from a permanently invalid history request.
	verdict := r.Read != nil && r.Read.AnswerContinuation != nil
	freshCut := r.Turns != nil && r.Turns.Cursor == "" && r.Turns.ItemLimit == 1
	if verdict || freshCut {
		return appwire.WireError{Code: appwire.CodeUnavailable, Message: message, Data: appwire.ErrorData{
			EvenerErrorInfo: appwire.ErrorActionUnavailable, RetryDisposition: appwire.RetryDispositionAutomatic,
		}}
	}
	return appwire.InvalidRequest(message)
}

func managerControlTarget(c appwire.SessionControlRequest) (ref, id string) {
	switch c.Action {
	case "approval":
		return c.Approval.Ref, c.Approval.ThreadID
	case "resume":
		return c.Resume.Ref, c.Resume.Session
	case "fork":
		return c.Fork.Ref, ""
	case "clear":
		return c.Clear.Ref, ""
	case "model":
		return c.Model.Ref, ""
	case "vision_model":
		return c.VisionModel.Ref, ""
	case "reasoning_effort":
		return c.ReasoningEffort.Ref, ""
	case "compact":
		return c.Compact.Ref, ""
	case "drain_queue":
		return c.DrainQueue.Ref, ""
	case "promote_queued":
		return c.PromoteQueued.Ref, ""
	case "cancel_queued":
		return c.CancelQueued.Ref, ""
	case "rename":
		return c.Rename.Ref, ""
	case "goal":
		return c.Goal.Ref, ""
	case "human_notes":
		return c.HumanNotes.Ref, ""
	case "remove_url":
		return c.RemoveURL.Ref, ""
	case "archive":
		return hubRefFromTreeNodeID(c.Archive.ID).String(), ""
	case "delete":
		return c.Delete.Ref, ""
	case "pin":
		return hubRefFromTreeNodeID(c.Pin.SessionRef).String(), ""
	case "unpin":
		return hubRefFromTreeNodeID(c.Unpin.SessionRef).String(), ""
	}
	return "", ""
}

func managerStopTarget(s appwire.SessionStopRequest) (ref, id string) {
	switch s.Mode {
	case "interrupt":
		return s.Interrupt.Ref, s.Interrupt.ThreadID
	case "delegate":
		return s.Delegate.Ref, s.Delegate.ThreadID
	case "owned_delegate":
		return s.OwnedDelegate.Ref, ""
	case "job":
		return s.Job.Ref, ""
	case "shutdown":
		return s.Shutdown.Ref, ""
	case "force_stop":
		return s.ForceStop.Ref, ""
	}
	return "", ""
}
