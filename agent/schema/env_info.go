package schema

// ResourceCaps records the effective CPU and memory available to the process.
// Zero values mean that the corresponding value could not be established
// without treating an untrusted host observation as a container fact.
type ResourceCaps struct {
	CPUs     float64 `json:"cpus,omitempty"`
	MemoryMB int64   `json:"memory_mb,omitempty"` // whole MiB, rounded down
}

// EnvironmentInfo holds the working directory, platform, version, date, and
// git/workspace details describing the environment an agent runs in.
type EnvironmentInfo struct {
	WorkingDir            string        `json:"working_dir"`                        // the agent's working directory
	Platform              string        `json:"platform"`                           // OS platform (e.g. "darwin")
	OSVersion             string        `json:"os_version"`                         // human-readable OS version
	Today                 string        `json:"today"`                              // YYYY-MM-DD
	KnowledgeCutoff       string        `json:"knowledge_cutoff"`                   // YYYY-MM-DD
	IsGitRepo             bool          `json:"is_git_repo"`                        // whether WorkingDir is inside a git repo
	GitBranch             string        `json:"git_branch,omitempty"`               // current branch name
	GitOriginURL          string        `json:"git_origin_url,omitempty"`           // "origin" remote URL
	GitRepository         string        `json:"git_repository,omitempty"`           // the owning hub's normalized repository identity of git_origin_url; set on a remote row's meta, empty on a session's own record
	GitModifiedFiles      int           `json:"git_modified_files"`                 // count of tracked files with changes
	GitUntrackedFiles     int           `json:"git_untracked_files"`                // count of untracked files
	GitStatusUnknown      bool          `json:"git_status_unknown,omitempty"`       // true when the status read was truncated or failed, so the counts above are not a claim
	GitSnapshotFailed     bool          `json:"git_snapshot_failed,omitempty"`      // true when a git probe could not run or was cut short, so absent values below are not a claim about the repository
	GitRecentCommitTitles []string      `json:"git_recent_commit_titles,omitempty"` // recent commit subject lines
	Workspace             WorkspaceInfo `json:"workspace"`                          // detected build/workspace layout
	Resources             *ResourceCaps `json:"resources,omitempty"`                // effective process resource caps, when observable
}
