package schema

import (
	"encoding/json"
	"testing"
)

func TestSessionMetaHomeDirPrefersProjectDirWithLegacyFallback(t *testing.T) {
	cases := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{
			name: "recorded project dir wins over worktree and runtime",
			meta: SessionMeta{
				ProjectDir:          "/original",
				WorktreePath:        "/worktree",
				WorktreeRestoreRoot: "/root",
				EnvInfo:             EnvironmentInfo{WorkingDir: "/runtime"},
			},
			want: "/original",
		},
		{
			name: "recorded project dir without worktree",
			meta: SessionMeta{
				ProjectDir: "/original",
				EnvInfo:    EnvironmentInfo{WorkingDir: "/runtime"},
			},
			want: "/original",
		},
		{
			name: "legacy worktree falls back to restore root",
			meta: SessionMeta{
				WorktreePath:        "/worktree",
				WorktreeRestoreRoot: "/root",
				EnvInfo:             EnvironmentInfo{WorkingDir: "/runtime"},
			},
			want: "/root",
		},
		{
			name: "legacy non-worktree falls back to working dir",
			meta: SessionMeta{
				EnvInfo: EnvironmentInfo{WorkingDir: "/runtime"},
			},
			want: "/runtime",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.meta.HomeDir(); got != tc.want {
				t.Errorf("HomeDir() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSessionMeta_ProjectDirJSONRoundTrip(t *testing.T) {
	meta := SessionMeta{ID: "01PROJECTDIRROUNDTRIP001", ProjectDir: "/original/project"}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got SessionMeta
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.ProjectDir != meta.ProjectDir {
		t.Errorf("ProjectDir = %q, want %q", got.ProjectDir, meta.ProjectDir)
	}

	zeroData, err := json.Marshal(SessionMeta{ID: "01PROJECTDIRZERO001"})
	if err != nil {
		t.Fatalf("marshal zero: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(zeroData, &raw); err != nil {
		t.Fatalf("unmarshal zero raw: %v", err)
	}
	if _, present := raw["project_dir"]; present {
		t.Errorf("zero-value SessionMeta JSON unexpectedly has key %q: %s", "project_dir", zeroData)
	}
}
