package hub

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

// treeProjects returns the project rows of the current tree, active and
// archived, and maps each session the tree files to its project. It waits for
// a current build the way a navigation read does, and reads both from the one
// build so rows and sessions cannot come from different trees.
func (s *NavigationService) treeProjects(ctx context.Context) ([]hubcore.TreeProject, map[string]identifier.Project, error) {
	if _, err := s.ensureSnapshot(ctx, false, nil); err != nil {
		return nil, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return nil, nil, navigationUnavailable(errors.New("navigation core unavailable"))
	}
	return navigationProjectBuckets(s.core.projection.inputs.Tree).all(), s.core.projection.inputs.SessionProjects, nil
}

// projectRoster answers another hub's request for this hub's own projects and
// running sessions, which is what a project message needs to pick and address
// its receivers. The rows name this hub's own projects alone, because a project
// it holds for one of its hosts belongs to that host's own answer. A running
// session keeps its ref under the name the asking hub uses for this one, and
// what it says about itself stays with the listing: the branch and whiteboard
// are not read here.
func (o *sessionOperations) projectRoster(ctx context.Context, params appwire.ProjectRosterParams) (appwire.ProjectRosterResponse, error) {
	response := appwire.ProjectRosterResponse{Projects: []appwire.ProjectRosterProject{}, Sessions: []appwire.SessionPeer{}}
	if !o.cfg.PeerMessaging {
		return response, errPeerMessagingOff
	}
	// A project key names one project on this hub, so its repository is
	// looked up by key when the session rows are built.
	projects, index, err := o.ownProjects(ctx)
	if err != nil {
		return response, err
	}
	response.Projects = projects
	if params.Cursor != "" {
		// The project rows are the same on every page; the first page carries them.
		response.Projects = []appwire.ProjectRosterProject{}
	}

	entries := map[string]hubcore.LiveEntry{}
	var sessions []appwire.Thread
	for _, entry := range o.cfg.Roster.Listing() {
		ref, ok := requalifyRef(peerRef(entry), appwire.LocalSourceID, params.Source)
		if entry.Crashed || !ok {
			continue
		}
		entries[ref] = entry
		sessions = append(sessions, appwire.Thread{CreatedAt: entry.StartedAt.UnixMilli(), Evener: appwire.EvenerThread{Ref: ref}})
	}
	sessions = sortDiscoveryThreads(sessions)
	if params.Cursor != "" {
		key, err := decodeDiscoveryCursor(params.Cursor)
		if err != nil {
			return response, appwire.InvalidParams("invalid project roster cursor")
		}
		sessions = discoveryRowsAfter(sessions, key)
	}
	// resume continues after the last row on the page.
	resume := ""
	for _, row := range sessions {
		entry := entries[row.Evener.Ref]
		peer := o.peerFromEntry(row.Evener.Ref, entry, index)
		peer.Whiteboard = ""
		cursor := encodeDiscoveryCursor(row)
		page := appwire.ProjectRosterResponse{
			Projects: response.Projects, Sessions: slices.Concat(response.Sessions, []appwire.SessionPeer{peer}), NextCursor: cursor,
		}
		fits, err := projectRosterPageFits(page)
		if err != nil {
			return response, err
		}
		if !fits && len(response.Sessions) > 0 {
			response.NextCursor = resume
			break
		}
		response.Sessions = append(response.Sessions, peer)
		resume = cursor
	}
	return response, nil
}

// treeIndex is what one read of the current tree gives a listing or a send:
// this hub's own projects' repositories by project key, and each running
// session's project as navigation filed it under.
type treeIndex struct {
	repositories map[string]string
	recorded     map[string]identifier.Project
}

// ownProjects reads the current tree through the repository index and returns
// this hub's own projects, the rows a roster lists, and the tree index that
// listings and sends read. A project the hub holds for one of its hosts
// belongs to that host's own answer, so those rows are not read.
func (o *sessionOperations) ownProjects(ctx context.Context) ([]appwire.ProjectRosterProject, treeIndex, error) {
	if o.navigation == nil {
		return nil, treeIndex{}, appwire.Unavailable("navigation unavailable")
	}
	rows, recorded, err := o.navigation.treeProjects(ctx)
	if err != nil {
		return nil, treeIndex{}, err
	}
	projects := []appwire.ProjectRosterProject{}
	index := treeIndex{repositories: map[string]string{}, recorded: recorded}
	byRepository := hubcore.BuildRepositoryIndex(rows)
	for _, repository := range slices.Sorted(maps.Keys(byRepository)) {
		for _, member := range byRepository[repository] {
			if member.Source != "" {
				continue
			}
			projects = append(projects, appwire.ProjectRosterProject{
				Key: member.Key, WorkingDir: member.WorkingDir, Repository: repository,
			})
			index.repositories[member.Key] = repository
		}
	}
	return projects, index, nil
}

// projectRosterPageFits holds a roster page to the bounds the bridge holds a
// session listing to: a count of sessions and a size in bytes, the project
// rows of the first page included.
func projectRosterPageFits(page appwire.ProjectRosterResponse) (bool, error) {
	raw, err := json.Marshal(page)
	return len(page.Sessions) <= peersPageLimit && len(raw) <= peersPageMaxJSONBytes, err
}

// liveProject is the project the tree keys a running session by: the one
// navigation filed it under, which keeps a saved identity for a directory
// that no longer resolves, or for a session navigation has not seen yet the
// one its working directory resolves to now.
func (o *sessionOperations) liveProject(entry hubcore.LiveEntry, index treeIndex) (identifier.Project, bool) {
	if project, ok := index.recorded[entry.SessionID]; ok && project.ID != "" {
		return project, true
	}
	project, err := threadProjectResolver(o.cfg)(entry.WorkingDir)
	if err != nil || project.ID == "" {
		return identifier.Project{}, false
	}
	return project, true
}

// liveProjectKey is the key the tree gives a running session: its project's
// canonical identity, or the shared no-project key when its directory
// resolves to none.
func (o *sessionOperations) liveProjectKey(entry hubcore.LiveEntry, index treeIndex) string {
	if project, ok := o.liveProject(entry, index); ok {
		return project.ID
	}
	return "no-project"
}
