package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

const (
	peersPageLimit = 25
	// peersPageMaxJSONBytes keeps a page below job_list's result cap, which
	// cuts text without regard for JSON. A page sheds whole rows instead.
	peersPageMaxJSONBytes = 16 << 10
	// These bound one row's free text, so a single row always fits a page.
	peerNameMaxRunes       = 200
	peerTaskMaxRunes       = 300
	peerWhiteboardMaxRunes = 1000
)

var errPeerMessagingOff = appwire.InvalidRequest("peer messaging is off on this hub (peer_messaging in hub.toml)")

// peers lists the sessions caller can message: this hub's, then those of each
// connected hub. A hub that cannot answer is named and skipped.
func (o *sessionOperations) peers(ctx context.Context, caller appwire.ManagerView, p appwire.SessionPeersRequest) (appwire.SessionPeersResponse, error) {
	response := appwire.SessionPeersResponse{Peers: []appwire.SessionPeer{}}
	if !o.cfg.PeerMessaging {
		return response, errPeerMessagingOff
	}
	at, err := decodePeersCursor(p.Cursor)
	if err != nil {
		return response, err
	}
	// One tree read serves the rows and the scope, which names the caller's
	// own project on every page, including one that resumes a hub's cursor.
	repositories := o.listingRepositories(ctx)
	response.Scope = o.callerScope(caller.Ref, repositories)
	if at.Source == "" {
		page, err := o.localPeers(ctx, caller.Ref, appwire.SessionPeersRequest{Search: p.Search, Cursor: at.Cursor}, repositories, response.Scope)
		if err != nil {
			return response, err
		}
		response.Peers = page.Peers
		if page.NextCursor != "" {
			response.NextCursor, err = peersCursor{Cursor: page.NextCursor}.encode()
			return response, err
		}
	}
	hubs := o.peerHubs()
	if at.Source != "" && !slices.ContainsFunc(hubs, func(h peerHub) bool { return h.source == at.Source }) {
		response.Unreachable = append(response.Unreachable, at.Source)
	}
	for _, hub := range hubs {
		if hub.source < at.Source {
			continue
		}
		request := appwire.SessionPeersRequest{Search: p.Search, Source: hub.source}
		if hub.source == at.Source {
			request.Cursor = at.Cursor
		}
		page, err := hub.list(ctx, request)
		if err != nil {
			response.Unreachable = append(response.Unreachable, hub.source)
			continue
		}
		// A hub's cursor names the end of its page, so a page is taken whole or
		// left for the next request.
		restart, err := peersCursor{Source: hub.source, Cursor: request.Cursor}.encode()
		if err != nil {
			return response, err
		}
		merged := response
		merged.Peers = append(slices.Clip(response.Peers), page.Peers...)
		merged.NextCursor = restart
		fits, err := peersPageFits(merged)
		if err != nil {
			return response, err
		}
		if len(response.Peers) > 0 && !fits {
			response.NextCursor = restart
			return response, nil
		}
		response.Peers = merged.Peers
		if page.NextCursor != "" {
			response.NextCursor, err = peersCursor{Source: hub.source, Cursor: page.NextCursor}.encode()
			return response, err
		}
	}
	return response, nil
}

// localPeers answers from the roster alone: only a running session has a row.
// Rows borrow discovery's order and cursor, so a page resumes in place after
// its last session exits. repositories is the tree's repository index, empty
// when the tree could not be read; scope is the scope the page leaves room
// for.
func (o *sessionOperations) localPeers(ctx context.Context, caller string, p appwire.SessionPeersRequest, repositories map[string]string, scope *appwire.SessionCallerScope) (appwire.SessionPeersResponse, error) {
	response := appwire.SessionPeersResponse{Peers: []appwire.SessionPeer{}}
	if !o.cfg.PeerMessaging {
		return response, errPeerMessagingOff
	}
	source := cmp.Or(p.Source, appwire.LocalSourceID)
	var rows []appwire.Thread
	entries := map[string]hubcore.LiveEntry{}
	for _, entry := range o.cfg.Roster.Listing() {
		ref := peerRef(entry)
		if entry.Crashed || ref == caller {
			continue
		}
		ref, _ = requalifyRef(ref, appwire.LocalSourceID, source)
		entries[ref] = entry
		rows = append(rows, appwire.Thread{CreatedAt: entry.StartedAt.UnixMilli(), Evener: appwire.EvenerThread{Ref: ref}})
	}
	rows = sortDiscoveryThreads(rows)
	if p.Cursor != "" {
		key, err := decodeDiscoveryCursor(p.Cursor)
		if err != nil {
			return response, appwire.InvalidParams("invalid peers cursor")
		}
		rows = discoveryRowsAfter(rows, key)
	}
	search := strings.ToLower(strings.TrimSpace(p.Search))
	branches := map[string]string{}
	// resume continues after the last row on the page.
	resume := ""
	for _, row := range rows {
		peer := o.peerFromEntry(row.Evener.Ref, entries[row.Evener.Ref], repositories)
		branch, known := branches[peer.CWD]
		if !known {
			branch = o.peerBranch(ctx, peer)
			branches[peer.CWD] = branch
		}
		peer.Branch = branch
		if !peerMatches(peer, search) {
			continue
		}
		cursor := encodeDiscoveryCursor(row)
		fits, err := peersPageFits(appwire.SessionPeersResponse{Peers: slices.Concat(response.Peers, []appwire.SessionPeer{peer}), Scope: scope, NextCursor: cursor})
		if err != nil {
			return response, err
		}
		if !fits && len(response.Peers) > 0 {
			response.NextCursor = resume
			break
		}
		response.Peers = append(response.Peers, peer)
		resume = cursor
	}
	return response, nil
}

func peersPageFits(page appwire.SessionPeersResponse) (bool, error) {
	raw, err := json.Marshal(page)
	return len(page.Peers) <= peersPageLimit && len(raw) <= peersPageMaxJSONBytes, err
}

func peerRef(entry hubcore.LiveEntry) string {
	return appsource.LocalDaemonWorkspaceRef(appwire.LocalSourceID, entry.Entry, cmp.Or(entry.SessionID, entry.ThreadID))
}

// peerBranch asks git, because a saved branch is the one the session started
// on.
func (o *sessionOperations) peerBranch(ctx context.Context, peer appwire.SessionPeer) string {
	if peer.CWD == "" {
		return ""
	}
	return hubGitHead(ctx, o.cfg, appwire.GitHeadParams{CWD: peer.CWD}).Head
}

// peerFromEntry is the row for one running session. Name, Tasks and
// Whiteboard are that session's own words. The project facts are what a
// project message addresses it by: the instance running now, its project's
// key and the repository that project's tree row recorded, which
// repositories holds by key.
func (o *sessionOperations) peerFromEntry(ref string, entry hubcore.LiveEntry, repositories map[string]string) appwire.SessionPeer {
	id := cmp.Or(entry.SessionID, entry.ThreadID)
	peer := appwire.SessionPeer{
		Ref:        ref,
		Name:       entry.ProbedName(),
		CWD:        cmp.Or(entry.CurrentWorkingDir, entry.WorkingDir),
		Status:     entry.Status,
		Whiteboard: truncateNavigationRunes(entry.AgentNote, peerWhiteboardMaxRunes),
		InstanceID: cmp.Or(entry.RosterInstanceID, entry.SessionID),
	}
	peer.ProjectKey = o.liveProjectKey(entry)
	peer.Repository = repositories[peer.ProjectKey]
	if peer.CWD != "" {
		peer.Project = filepath.Base(peer.CWD)
		if project, err := threadProjectResolver(o.cfg)(peer.CWD); err == nil {
			peer.Project = filepath.Base(project.CanonicalPath)
		}
	}
	if peer.Name == "" {
		if past, ok := o.cfg.Past.FindIndexed(id); ok {
			_, peer.Name = pastRowThreadTitle(past.Row())
		}
	}
	peer.Name = truncateNavigationRunes(cmp.Or(peer.Name, hubcore.ShortID(id)), peerNameMaxRunes)
	if tasks := entry.Tasks; tasks != nil && tasks.Total > 0 {
		peer.Tasks = &appwire.SessionPeerTasks{Done: tasks.Done, Total: tasks.Total}
		if tasks.Current != nil {
			peer.Tasks.Current = truncateNavigationRunes(tasks.Current.Description, peerTaskMaxRunes)
		}
	}
	return peer
}

// callerScope is the caller's own project. Git names it by the repository
// its tree row recorded; otherwise the project is its key, the one rows carry
// as projectKey, on the caller's host, the source its own session refs use.
// A caller with no directory has no project to name.
func (o *sessionOperations) callerScope(caller string, repositories map[string]string) *appwire.SessionCallerScope {
	callerEntry, _ := o.liveEntry(caller)
	project, ok := o.liveProject(callerEntry)
	if !ok {
		return nil
	}
	scope := appwire.SessionCallerScope{Repository: repositories[project.ID]}
	if scope.Repository == "" {
		scope.Directory, scope.Host = project.ID, appwire.LocalSourceID
	}
	return &scope
}

// listingRepositories is the repository index one listing reads. Only the
// tree holds it, so a failed read yields none: rows then carry no repository
// and the caller's scope names its directory rung until the tree reads again.
// Navigation logs the failed build itself.
func (o *sessionOperations) listingRepositories(ctx context.Context) map[string]string {
	_, repositories, err := o.ownProjects(ctx)
	if err != nil {
		return nil
	}
	return repositories
}

func peerMatches(peer appwire.SessionPeer, search string) bool {
	text := []string{peer.Ref, peer.Name, peer.Project, peer.Repository, peer.CWD, peer.Branch, peer.Status, peer.Whiteboard}
	if peer.Tasks != nil {
		text = append(text, peer.Tasks.Current)
	}
	return strings.Contains(strings.ToLower(strings.Join(text, "\n")), search)
}
