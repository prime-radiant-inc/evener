package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// treeProjects returns the project rows of the current tree, active and
// archived. It waits for a current build the way a navigation read does.
func (s *NavigationService) treeProjects(ctx context.Context) ([]hubcore.TreeProject, error) {
	if _, err := s.ensureSnapshot(ctx, false, nil); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return nil, navigationUnavailable(errors.New("navigation core unavailable"))
	}
	return navigationProjectBuckets(s.core.projection.inputs.Tree).all(), nil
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
	if o.navigation == nil {
		return response, appwire.Unavailable("navigation unavailable")
	}
	rows, err := o.navigation.treeProjects(ctx)
	if err != nil {
		return response, err
	}
	// A project key names one project on this hub, so its repository is
	// looked up by key when the session rows are built.
	repositories := map[string]string{}
	index := hubcore.BuildRepositoryIndex(rows)
	for _, repository := range slices.Sorted(maps.Keys(index)) {
		for _, member := range index[repository] {
			if member.Source != "" {
				continue
			}
			response.Projects = append(response.Projects, appwire.ProjectRosterProject{
				Key: member.Key, WorkingDir: member.WorkingDir, Repository: repository,
			})
			repositories[member.Key] = repository
		}
	}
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
		peer := o.peerFromEntry(row.Evener.Ref, entry)
		peer.Whiteboard = ""
		peer.InstanceID = cmp.Or(entry.RosterInstanceID, entry.SessionID)
		peer.ProjectKey = o.liveProjectKey(entry)
		peer.Repository = repositories[peer.ProjectKey]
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

// projectRosterPageFits holds a roster page to the bounds the bridge holds a
// session listing to: a count of sessions and a size in bytes, the project
// rows of the first page included.
func projectRosterPageFits(page appwire.ProjectRosterResponse) (bool, error) {
	raw, err := json.Marshal(page)
	return len(page.Sessions) <= peersPageLimit && len(raw) <= peersPageMaxJSONBytes, err
}

// liveProjectKey is the key the tree gives a running session: its project's
// canonical identity, or the shared no-project key when its directory
// resolves to none.
func (o *sessionOperations) liveProjectKey(entry hubcore.LiveEntry) string {
	if project, err := threadProjectResolver(o.cfg)(entry.WorkingDir); err == nil && project.ID != "" {
		return project.ID
	}
	return "no-project"
}
