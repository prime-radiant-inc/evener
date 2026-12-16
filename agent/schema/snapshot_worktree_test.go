package schema

import (
	"encoding/json"
	"testing"

	"github.com/spf13/afero"
)

// TestSessionMeta_WorktreeFieldsJSONRoundTrip covers the native worktree tools
// spec §7 "Persistence and resume" persisted fields: WorktreePath,
// WorktreeManaged, and WorktreeRestoreRoot must survive a JSON marshal/unmarshal
// round-trip byte-identically, since RestoreSessionFromMeta reads them straight
// off the decoded struct.
func TestSessionMeta_WorktreeFieldsJSONRoundTrip(t *testing.T) {
	meta := SessionMeta{
		ID:                  "01WORKTREEMETAROUNDTRIP001",
		ProjectDir:          "/repo",
		WorktreePath:        "/repo/.worktrees/proj/lane-a",
		WorktreeManaged:     true,
		WorktreeRestoreRoot: "/repo",
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got SessionMeta
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.WorktreePath != meta.WorktreePath {
		t.Errorf("WorktreePath = %q, want %q", got.WorktreePath, meta.WorktreePath)
	}
	if got.ProjectDir != meta.ProjectDir {
		t.Errorf("ProjectDir = %q, want %q", got.ProjectDir, meta.ProjectDir)
	}
	if got.WorktreeManaged != meta.WorktreeManaged {
		t.Errorf("WorktreeManaged = %v, want %v", got.WorktreeManaged, meta.WorktreeManaged)
	}
	if got.WorktreeRestoreRoot != meta.WorktreeRestoreRoot {
		t.Errorf("WorktreeRestoreRoot = %q, want %q", got.WorktreeRestoreRoot, meta.WorktreeRestoreRoot)
	}

	// The non-managed / not-in-a-worktree zero value must omit all three
	// fields from the wire form (omitempty) — a resumed session with no
	// worktree history should not grow persisted cruft.
	zero := SessionMeta{ID: "01WORKTREEMETAZEROVALUE001"}
	zeroData, err := json.Marshal(zero)
	if err != nil {
		t.Fatalf("marshal zero: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(zeroData, &raw); err != nil {
		t.Fatalf("unmarshal zero raw: %v", err)
	}
	for _, key := range []string{"project_dir", "worktree_path", "worktree_managed", "worktree_restore_root"} {
		if _, present := raw[key]; present {
			t.Errorf("zero-value SessionMeta JSON unexpectedly has key %q: %s", key, zeroData)
		}
	}
}

// TestSessionMeta_HomeDirPrefersProjectDir pins the split between the
// session's project/home directory and its runtime working directory: a
// resume --dir or a worktree entry moves EnvInfo.WorkingDir, never ProjectDir.
func TestSessionMeta_HomeDirPrefersProjectDir(t *testing.T) {
	cases := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{
			name: "project dir wins over runtime and worktree paths",
			meta: SessionMeta{
				ProjectDir:          "/projects/a",
				EnvInfo:             EnvironmentInfo{WorkingDir: "/projects/b"},
				WorktreePath:        "/state/worktrees/a/lane",
				WorktreeRestoreRoot: "/projects/b",
			},
			want: "/projects/a",
		},
		{
			name: "legacy worktree record falls back to restore root",
			meta: SessionMeta{
				EnvInfo:             EnvironmentInfo{WorkingDir: "/state/worktrees/a/lane"},
				WorktreePath:        "/state/worktrees/a/lane",
				WorktreeRestoreRoot: "/projects/a",
			},
			want: "/projects/a",
		},
		{
			name: "legacy non-worktree record falls back to working dir",
			meta: SessionMeta{EnvInfo: EnvironmentInfo{WorkingDir: "/projects/a"}},
			want: "/projects/a",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.meta.HomeDir(); got != tc.want {
				t.Fatalf("HomeDir() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestSessionMeta_WorktreeFieldsFileRoundTrip covers the same fields through
// the actual SaveSessionMeta/LoadSessionMeta disk path (afero-backed).
func TestSessionMeta_WorktreeFieldsFileRoundTrip(t *testing.T) {
	mem := afero.NewMemMapFs()
	meta := SessionMeta{
		ID:                  "01WORKTREEMETAFILEROUND001",
		WorktreePath:        "/repo/.worktrees/proj/lane-b",
		WorktreeManaged:     false,
		WorktreeRestoreRoot: "/repo",
	}
	if err := SaveSessionMetaWithFS(mem, "/state", meta); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := loadSessionMetaFS(mem, "/state", meta.ID)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.WorktreePath != meta.WorktreePath || got.WorktreeManaged != meta.WorktreeManaged || got.WorktreeRestoreRoot != meta.WorktreeRestoreRoot {
		t.Errorf("round-trip = %+v, want worktree fields matching %+v", got, meta)
	}
}
