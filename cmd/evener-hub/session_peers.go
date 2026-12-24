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
	// These bound one row's free text, so a single row fits a full-size page.
	peerNameMaxRunes       = 200
	peerTaskMaxRunes       = 300
	peerWhiteboardMaxRunes = 1000
	// peerShortWhiteboardMaxRunes is what is left of a row's whiteboard when the
	// caller's own limit is smaller than the row.
	peerShortWhiteboardMaxRunes = 40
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
	entries := map[string]hubcore.LiveEntry{}
	for _, entry := range o.cfg.Roster.Listing() {
		ref := peerRef(entry)
		if entry.Crashed || ref == caller.Ref {
			continue
		}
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
	maxBytes := peersPageMaxJSONBytes
	if p.MaxBytes > 0 {
		maxBytes = min(maxBytes, p.MaxBytes)
	}
	search := strings.ToLower(strings.TrimSpace(p.Search))
	branches := map[string]string{}
	// resume continues after the last row on the page.
	resume := ""
	for _, row := range rows {
		peer := o.peerFromEntry(entries[row.Evener.Ref])
		branch, known := branches[peer.CWD]
		if !known {
			branch = o.peerBranch(ctx, peer)
			branches[peer.CWD] = branch
		}
		peer.Branch = branch
		if !peerMatches(peer, search) {
			continue
		}
		if len(response.Peers) == peersPageLimit {
			response.NextCursor = resume
			break
		}
		cursor := encodeDiscoveryCursor(row)
		fits, err := peersPageFits(response.Peers, peer, cursor, maxBytes)
		if err != nil {
			return response, err
		}
		if !fits && len(response.Peers) > 0 {
			response.NextCursor = resume
			break
		}
		if !fits {
			peer.Whiteboard = truncateNavigationRunes(peer.Whiteboard, peerShortWhiteboardMaxRunes)
			peer.Tasks = nil
			if fits, err = peersPageFits(nil, peer, cursor, maxBytes); err != nil {
				return response, err
			}
			if !fits {
				return response, appwire.InvalidParams("this session's job_list output limit is too small to describe a peer")
			}
		}
		response.Peers = append(response.Peers, peer)
		resume = cursor
	}
	return response, nil
}

// peersPageFits reports whether a page of rows, then peer, then a cursor stays
// within maxBytes of JSON.
func peersPageFits(rows []appwire.SessionPeer, peer appwire.SessionPeer, cursor string, maxBytes int) (bool, error) {
	raw, err := json.Marshal(appwire.SessionPeersResponse{Peers: append(slices.Clone(rows), peer), NextCursor: cursor})
	return len(raw) <= maxBytes, err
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
