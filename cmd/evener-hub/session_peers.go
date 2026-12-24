package hub

import (
	"cmp"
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
)

// peers answers from the roster alone: only a running session has a row. Rows
// borrow discovery's order and cursor, so a page resumes in place after its
// last session exits.
func (o *sessionOperations) peers(caller appwire.ManagerView, p appwire.SessionPeersRequest) (appwire.SessionPeersResponse, error) {
	response := appwire.SessionPeersResponse{Peers: []appwire.SessionPeer{}}
	if !o.cfg.PeerMessaging {
		return response, appwire.InvalidRequest("peer messaging is off on this hub (peer_messaging in hub.toml)")
	}
	var rows []appwire.Thread
	peers := map[string]appwire.SessionPeer{}
	search := strings.ToLower(strings.TrimSpace(p.Search))
	for _, entry := range o.cfg.Roster.List() {
		peer := o.peerFromEntry(entry)
		if entry.Crashed || peer.Ref == caller.Ref || !peerMatches(peer, search) {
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
	for i, row := range rows {
		peer := peers[row.Evener.Ref]
		raw, err := json.Marshal(peer)
		if err != nil {
			return response, err
		}
		size += len(raw) + 1
		if i > 0 && (i == peersPageLimit || size > peersPageMaxJSONBytes) {
			response.NextCursor = encodeDiscoveryCursor(rows[i-1])
			break
		}
		response.Peers = append(response.Peers, peer)
	}
	return response, nil
}

func (o *sessionOperations) peerFromEntry(entry hubcore.LiveEntry) appwire.SessionPeer {
	id := cmp.Or(entry.SessionID, entry.ThreadID)
	peer := appwire.SessionPeer{
		Ref:        appsource.LocalDaemonWorkspaceRef(appwire.LocalSourceID, entry.Entry, id),
		Name:       entry.ProbedName(),
		CWD:        entry.WorkingDir,
		Status:     entry.Status,
		Whiteboard: entry.AgentNote,
	}
	if path := cmp.Or(entry.Project.CanonicalPath, entry.WorkingDir); path != "" {
		peer.Project = filepath.Base(path)
	}
	if past, ok := o.cfg.Past.FindForRead(id); ok {
		row := past.Row()
		peer.Branch = row.GitBranch
		if peer.Name == "" {
			_, peer.Name = pastRowThreadTitle(row)
		}
	}
	peer.Name = cmp.Or(peer.Name, hubcore.ShortID(id))
	if tasks := entry.Tasks; tasks != nil && tasks.Total > 0 {
		peer.Tasks = &appwire.SessionPeerTasks{Done: tasks.Done, Total: tasks.Total}
		if tasks.Current != nil {
			peer.Tasks.Current = tasks.Current.Description
		}
	}
	return peer
}

func peerMatches(peer appwire.SessionPeer, search string) bool {
	text := []string{peer.Ref, peer.Name, peer.Project, peer.CWD, peer.Branch, peer.Whiteboard}
	if peer.Tasks != nil {
		text = append(text, peer.Tasks.Current)
	}
	return strings.Contains(strings.ToLower(strings.Join(text, "\n")), search)
}
