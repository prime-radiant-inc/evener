package hub

import (
	"context"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
)

type sessionDeleteHandler func(context.Context, appwire.SessionDeleteParams) (appwire.SessionDeleteResponse, error)

func registerSessionDeleteHandler(server *appserver.Server, handler sessionDeleteHandler) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerSessionDelete, func(ctx context.Context, params appwire.SessionDeleteParams) (appwire.SessionDeleteResponse, error) {
		return handler(ctx, params)
	})
}

// sessionDelete removes one ended or confirmed-crashed local session without
// touching project siblings; IncludeChildren additionally removes that
// session's delegated ACP child transcripts. It reuses the project-deletion
// ownership and cleanup machinery so both destructive paths share the same
// liveness, reservation, artifact, and decision contracts.
func (s *WebServer) sessionDelete(ctx context.Context, params appwire.SessionDeleteParams) (appwire.SessionDeleteResponse, error) {
	ref, err := appwire.ParseRef(params.Ref)
	if err != nil {
		return appwire.SessionDeleteResponse{}, appwire.InvalidParams(err.Error())
	}
	if ref.SourceID != appwire.LocalSourceID {
		return appwire.SessionDeleteResponse{}, appwire.InvalidParams("only local sessions can be deleted")
	}
	threadID := ref.ThreadID
	if err := identifier.ValidateSessionID(threadID); err != nil {
		return appwire.SessionDeleteResponse{}, appwire.InvalidParams("invalid session ID: " + err.Error())
	}
	if s.cfg.Past == nil {
		return appwire.SessionDeleteResponse{}, appwire.InternalError("past index not configured")
	}
	// A committed session-tree generation outlives its root's metadata: the
	// retry must resume the remaining targets before the index decides whether
	// the root still exists.
	if record, ok := s.cfg.DeletionStore.DeletingSession(threadID); ok {
		return s.resumeSessionDelete(ctx, record)
	}

	stateDirs := map[string]string{}
	pe, indexed := s.cfg.Past.Find(threadID)
	if indexed {
		stateDirs[threadID] = pe.StateDir
	} else if stateDir, ok, err := metaLessACPChildStateDir(ctx, s.cfg, threadID); err != nil {
		return s.sessionDeleteResponse(ctx, nil, []projectDeleteSkip{{ID: threadID, Reason: err.Error()}}, "")
	} else if ok {
		pe.StateDir = stateDir
		stateDirs[threadID] = stateDir
		indexed = true
	}
	targets := []hubcore.DeletionTarget{{Ref: localAppRef(threadID), ThreadID: threadID}}
	// The conversation is every session it moved through. Each one left behind
	// would keep its messages, and the newest of them would take the row back. A
	// session it has since left stands for itself alone under its own ID.
	leftBehind := s.cfg.Past.RefSession(threadID) != s.cfg.Past.CurrentSession(threadID)
	if !leftBehind {
		for _, id := range s.cfg.Past.RootIndex().ConversationSessions(threadID) {
			if entry, ok := s.cfg.Past.Find(id); ok && id != threadID {
				stateDirs[id] = entry.StateDir
				targets = append(targets, hubcore.DeletionTarget{Ref: localAppRef(id), ThreadID: id})
			}
		}
	}
	if params.IncludeChildren && indexed && pe.Row().ACPHarness != "" && !pe.Row().IsSubagent {
		children, err := s.acpRootChildIDs(ctx, pe)
		if err != nil {
			return s.sessionDeleteResponse(ctx, nil, []projectDeleteSkip{{ID: threadID, Reason: err.Error()}}, "")
		}
		for _, childID := range children {
			if childID == threadID {
				continue
			}
			targets = append(targets, hubcore.DeletionTarget{Ref: localAppRef(childID), ThreadID: childID})
			if stateDirs[childID] != "" {
				continue
			}
			if child, ok := s.cfg.Past.Find(childID); ok {
				stateDirs[childID] = child.StateDir
			} else {
				stateDirs[childID] = pe.StateDir
			}
		}
	}
	projectID := projectKeyForStateDir(pe.StateDir)
	record := hubcore.DeletionRecord{Targets: targets}
	release, ownerErr := s.acquireProjectDeletionOwnership(ctx, record, stateDirs)
	if ownerErr != nil {
		// A canceled or expired request must fail, as the fresh project-delete
		// path does, rather than answer success-with-skip for a request that was
		// abandoned before it could decide.
		if err := ctx.Err(); err != nil {
			return appwire.SessionDeleteResponse{}, err
		}
		return s.sessionDeleteResponse(ctx, nil, []projectDeleteSkip{ownershipSkip(threadID, ownerErr)}, projectID)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	// Ownership is held but the request may have been abandoned while it waited;
	// fail before the destructive cleanup, as the fresh project-delete path does.
	if err := ctx.Err(); err != nil {
		return appwire.SessionDeleteResponse{}, err
	}
	if !indexed {
		// The shared owner confirmed absence. A prior deletion's tombstone
		// supplies the real bucket for retrying any unfinished artifact cleanup.
		if stateDir := stateDirs[threadID]; stateDir != "" {
			if err := s.cleanupProjectDeletionTarget(stateDir, threadID); err != nil {
				return s.sessionDeleteResponse(ctx, nil, []projectDeleteSkip{{ID: threadID, Reason: err.Error()}}, "")
			}
		}
		if decisionErrors := s.scrubSessionDecisions(threadID); len(decisionErrors) > 0 {
			return appwire.SessionDeleteResponse{}, appwire.InternalError(strings.Join(decisionErrors, "; "))
		}
		return s.sessionDeleteResponse(ctx, nil, nil, "")
	}

	if s.cfg.DeletionStore == nil {
		return appwire.SessionDeleteResponse{}, appwire.InternalError("deletion store is not configured")
	}
	if s.deletionStoreErr != nil {
		return appwire.SessionDeleteResponse{}, appwire.InternalError("load deletion state: " + s.deletionStoreErr.Error())
	}
	// Fence the target durably before the destructive cleanup, exactly as the
	// project-delete path does. A later read of this ref must settle as a
	// terminal deletion instead of retrying an unavailable source; a failed
	// cleanup leaves the fence in progress for the retry to finish.
	var fence hubcore.DeletionRecord
	if len(targets) > 1 {
		fence, err = s.cfg.DeletionStore.BeginSessionTree(projectID, threadID, targets)
	} else {
		fence, err = s.cfg.DeletionStore.BeginSession(projectID, targets[0])
	}
	if err != nil {
		return appwire.SessionDeleteResponse{}, appwire.InternalError("commit deletion fence: " + err.Error())
	}
	// The fence of a session the conversation has left is not the conversation's:
	// resuming it must not meet that fence.
	if leftBehind && s.cfg.ResumeLocks != nil {
		s.cfg.ResumeLocks.LeaveRecoveryGroup(threadID)
	}

	result := s.cleanupProjectDeletion(ctx, fence, stateDirs)
	if len(result.DecisionErrors) > 0 {
		return appwire.SessionDeleteResponse{}, appwire.InternalError(strings.Join(result.DecisionErrors, "; "))
	}
	release()
	release = nil
	return s.sessionDeleteResponse(ctx, result.Deleted, result.Skipped, projectID)
}

// resumeSessionDelete finishes a committed session-tree generation whose root
// metadata may already be gone. Ownership and cleanup follow the same contracts
// the fresh path uses, so the retry removes only what it can still own.
func (s *WebServer) resumeSessionDelete(ctx context.Context, record hubcore.DeletionRecord) (appwire.SessionDeleteResponse, error) {
	if s.cfg.DeletionStore == nil {
		return appwire.SessionDeleteResponse{}, appwire.InternalError("deletion store is not configured")
	}
	if s.deletionStoreErr != nil {
		return appwire.SessionDeleteResponse{}, appwire.InternalError("load deletion state: " + s.deletionStoreErr.Error())
	}
	release, ownerErr := s.acquireProjectDeletionOwnership(ctx, record, nil)
	if ownerErr != nil {
		if err := ctx.Err(); err != nil {
			return appwire.SessionDeleteResponse{}, err
		}
		return s.sessionDeleteResponse(ctx, nil, []projectDeleteSkip{ownershipSkip(ownerErr.ThreadID, ownerErr)}, record.ProjectID)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	if err := ctx.Err(); err != nil {
		return appwire.SessionDeleteResponse{}, err
	}
	result := s.cleanupProjectDeletion(ctx, record, nil)
	if len(result.DecisionErrors) > 0 {
		return appwire.SessionDeleteResponse{}, appwire.InternalError(strings.Join(result.DecisionErrors, "; "))
	}
	release()
	release = nil
	return s.sessionDeleteResponse(ctx, result.Deleted, result.Skipped, record.ProjectID)
}

// acpRootChildIDs is the set an ACP root's tree delete removes with it: every
// session reachable through index lineage links and every child the root's
// committed delegate journal owns.
func (s *WebServer) acpRootChildIDs(ctx context.Context, root hubcore.PastEntry) ([]string, error) {
	if s.cfg.Past == nil {
		return nil, nil
	}
	rootID := root.Row().ID
	entries, err := projectDeleteEntries(ctx, s.cfg.Past.All(), func(e hubcore.PastEntry) bool {
		return e.Row().ID == rootID
	})
	if err != nil {
		return nil, err
	}
	children := make([]string, 0, len(entries))
	for _, entry := range entries {
		if id := entry.Row().ID; id != rootID {
			children = append(children, id)
		}
	}
	return children, nil
}

func (s *WebServer) sessionDeleteResponse(
	ctx context.Context,
	deleted []string,
	skipped []projectDeleteSkip,
	project string,
) (appwire.SessionDeleteResponse, error) {
	wireSkipped := make([]appwire.DeletionSkip, len(skipped))
	for i, skip := range skipped {
		wireSkipped[i] = appwire.DeletionSkip(skip)
	}
	response := appwire.SessionDeleteResponse{
		Deleted:    append([]string{}, deleted...),
		Skipped:    wireSkipped,
		Navigation: s.emptyNavigationMutation(),
	}
	if len(deleted) == 0 {
		return response, nil
	}
	hint := navigationChangeHint{AllLoadedProjects: project == ""}
	if project != "" {
		hint.Projects = []string{project}
	}
	if s.navigation == nil {
		return appwire.SessionDeleteResponse{}, appwire.Unavailable("navigation unavailable")
	}
	response.Navigation = s.navigationAfterDeletion(ctx, hint)
	return response, nil
}
