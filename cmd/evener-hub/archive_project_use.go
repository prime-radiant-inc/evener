package hub

import (
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/execsupport/componentlog"
)

// unarchiveProjectsUsedSinceNewSessions clears a project's manual archive
// decision when the navigation snapshot carries a top-level session created
// after that decision. Navigation files an archived project's sessions as
// archived whatever their own decision says, so without this a session
// launched into an archived project is filed as archived at birth.
// It reports the first archive read or write that failed, so the caller can
// retry the reconcile instead of treating it as done — while still
// completing the work that did not fail: one unreadable session or failing
// write must not block other projects' unarchives.
func unarchiveProjectsUsedSinceNewSessions(archive *hubcore.ArchiveStore, snapshot navigationSnapshot) error {
	decisions, err := archive.DecisionStates()
	if err != nil {
		return err
	}
	if len(decisions) == 0 {
		return nil
	}
	var firstErr error
	roots := hubcore.NewRootIndex(snapshot.metas)
	running := hubcore.RunningSubagentIDs(snapshot.live)
	sessions := make([]hubcore.SessionProject, 0, len(snapshot.metas)+len(snapshot.live))
	seen := make(map[string]bool, len(snapshot.metas))
	for _, meta := range snapshot.metas {
		seen[meta.ID] = true
		// The project navigation files the session under, which for the
		// controller's own sessions is the controller's own view of the path
		// rather than the path's winning candidate.
		if project := snapshot.sessionProjects().For(meta.ID, hubcore.EffectiveWorkingDir(meta)); project.ID != "" {
			source := hubcore.SessionSourceFromID(meta.ID)
			sessions = append(sessions, sessionProject(source, project.ID, meta, !roots.TopLevel(meta.ID) || running[meta.ID]))
		}
	}
	// A session launched since the last past-index fold is still only in the
	// roster, so read its meta straight from its state dir. When navigation
	// already resolved the entry's project, skip the read unless that project
	// is archived.
	for _, live := range snapshot.live {
		if live.Crashed || live.SessionID == "" || live.StateDir == "" || seen[live.SessionID] {
			continue
		}
		source := hubcore.LiveEntrySource(live)
		// The entry carries the project the snapshot assigned it, the project
		// navigation files the session under; only an entry that arrived with
		// none is looked up by its session.
		projectID := live.Project.ID
		if projectID == "" {
			projectID = snapshot.sessionProjects().For(live.SessionID, live.WorkingDir).ID
		}
		if projectID != "" {
			if decision, ok := decisions[hubcore.ProjectDecisionKey(source, projectID)]; !ok || !decision.Archived {
				continue
			}
		}
		meta, err := schema.LoadSessionMeta(live.StateDir, live.SessionID)
		if err != nil {
			// Remember the failure and keep reconciling: the unreadable
			// session retries next wake (the caller leaves the gate
			// unsettled), while other projects' unarchives still land.
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if projectID == "" {
			if project := snapshot.sessionProjects().For(live.SessionID, hubcore.EffectiveWorkingDir(meta)); project.ID != "" {
				projectID = project.ID
			}
			if decision, ok := decisions[hubcore.ProjectDecisionKey(source, projectID)]; !ok || !decision.Archived {
				continue
			}
		}
		sessions = append(sessions, sessionProject(source, projectID, meta, meta.IsSubagent || !roots.TopLevel(meta.ID) || running[meta.ID]))
	}
	log := componentlog.New("hub")
	for _, key := range hubcore.ProjectsToUnarchive(decisions, sessions) {
		if _, err := archive.SetIfArchived(key.Source, key.Kind, key.ID, time.Now()); err != nil {
			log.Info("unarchive project", "project", key.ID, "source", key.Source, "err", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
	}
	return firstErr
}

// sessionProject fills the launch rule's inputs for one session.
func sessionProject(source, projectID string, meta schema.SessionMeta, subagent bool) hubcore.SessionProject {
	return hubcore.SessionProject{
		ProjectID: projectID,
		Source:    source,
		CreatedAt: meta.CreatedAt,
		Subagent:  subagent,
	}
}
