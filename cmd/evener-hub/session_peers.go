package hub

import (
	"cmp"
	"context"
	"encoding/json"
	"path/filepath"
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

// peers answers from the roster alone: only a running session has a row. Rows
// borrow discovery's order and cursor, so a page resumes in place after its
// last session exits.
func (o *sessionOperations) peers(ctx context.Context, caller appwire.ManagerView, p appwire.SessionPeersRequest) (appwire.SessionPeersResponse, error) {
	response := appwire.SessionPeersResponse{Peers: []appwire.SessionPeer{}}
	if !o.cfg.PeerMessaging {
		return response, appwire.InvalidRequest("peer messaging is off on this hub (peer_messaging in hub.toml)")
	}
	var rows []appwire.Thread
	peers := map[string]appwire.SessionPeer{}
	search := strings.ToLower(strings.TrimSpace(p.Search))
	for _, entry := range o.cfg.Roster.Listing() {
		if entry.Crashed || peerRef(entry) == caller.Ref {
			continue
		}
		peer := o.peerFromEntry(entry)
		if search != "" {
			peer.Branch = o.peerBranch(ctx, peer)
		}
		if !peerMatches(peer, search) {
			continue
		}
		peers[peer.Ref] = peer
		rows = append(rows, appwire.Thread{CreatedAt: entry.StartedAt.UnixMilli(), Evener: appwire.EvenerThread{Ref: peer.Ref}})
	}
	rows = sortDiscoveryThreads(rows)
	if p.Cursor != "" {
		key, err := decodeDiscoveryCursor(p.Cursor)
		if err != nil {
			return response, appwire.InvalidParams("invalid peers cursor")
		}
		rows = discoveryRowsAfter(rows, key)
	}
	// The envelope and its cursor are small and bounded; the rows are not.
	size := 512
	maxBytes := peersPageMaxJSONBytes
	if p.MaxBytes > 0 {
		maxBytes = min(maxBytes, p.MaxBytes)
	}
	for i, row := range rows {
		if i == peersPageLimit {
			response.NextCursor = encodeDiscoveryCursor(rows[i-1])
			break
		}
		peer := peers[row.Evener.Ref]
		if search == "" {
			peer.Branch = o.peerBranch(ctx, peer)
		}
		raw, err := json.Marshal(peer)
		if err != nil {
			return response, err
		}
		size += len(raw) + 1
		if i > 0 && size > maxBytes {
			response.NextCursor = encodeDiscoveryCursor(rows[i-1])
			break
		}
		response.Peers = append(response.Peers, peer)
	}
	return response, nil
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

func (o *sessionOperations) peerFromEntry(entry hubcore.LiveEntry) appwire.SessionPeer {
	id := cmp.Or(entry.SessionID, entry.ThreadID)
	peer := appwire.SessionPeer{
		Ref:        peerRef(entry),
		Name:       entry.ProbedName(),
		CWD:        cmp.Or(entry.CurrentWorkingDir, entry.WorkingDir),
		Status:     entry.Status,
		Whiteboard: truncateNavigationRunes(entry.AgentNote, peerWhiteboardMaxRunes),
	}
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

func peerMatches(peer appwire.SessionPeer, search string) bool {
	text := []string{peer.Ref, peer.Name, peer.Project, peer.CWD, peer.Branch, peer.Status, peer.Whiteboard}
	if peer.Tasks != nil {
		text = append(text, peer.Tasks.Current)
	}
	return strings.Contains(strings.ToLower(strings.Join(text, "\n")), search)
}
