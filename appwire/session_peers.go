package appwire

// SessionPeersRequest lists the other running top-level sessions on the
// caller's hub. Search matches any text a row shows.
type SessionPeersRequest struct {
	Search string `json:"search,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	// Source is set between hubs: what the asking hub calls the answering one.
	// Rows carry refs under it, so search and page limits see the final text.
	Source string `json:"source,omitempty"`
}

// SessionPeer is what one session may know about another: who it is, where it
// works and what it says it is doing. Name, Tasks and Whiteboard are that
// session's own words. ProjectKey, Repository and InstanceID are the facts a
// project message addresses a receiver by: its project's canonical key, the
// repository that project recorded, and the session instance running now.
// Repository is absent when the project recorded none or the hub could not
// read its tree.
type SessionPeer struct {
	Ref        string            `json:"ref"`
	Name       string            `json:"name"`
	Project    string            `json:"project,omitempty"`
	ProjectKey string            `json:"projectKey,omitempty"`
	Repository string            `json:"repository,omitempty"`
	InstanceID string            `json:"instanceId,omitempty"`
	CWD        string            `json:"cwd,omitempty"`
	Branch     string            `json:"branch,omitempty"`
	Status     string            `json:"status"`
	Tasks      *SessionPeerTasks `json:"tasks,omitempty"`
	Whiteboard string            `json:"whiteboard,omitempty"`
}

type SessionPeerTasks struct {
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Current string `json:"current,omitempty"`
}

type SessionPeersResponse struct {
	Peers      []SessionPeer `json:"peers"`
	NextCursor string        `json:"nextCursor,omitempty"`
	// Unreachable names the connected hosts whose sessions are missing.
	Unreachable []string `json:"unreachable,omitempty"`
	// Scope names the caller's own project, so the caller can tell which
	// listed rows work in that project. It is absent for a hub answering
	// another hub, which has no session caller, and for a caller whose
	// directory resolves to no project.
	Scope *SessionCallerScope `json:"scope,omitempty"`
}
