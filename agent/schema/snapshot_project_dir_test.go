package schema

import (
	"encoding/json"
	"os"
	"path/filepath"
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

func TestSessionMetaHomeGitOriginURL(t *testing.T) {
	cases := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{
			name: "recorded project origin wins over divergent runtime",
			meta: SessionMeta{
				ProjectDir:          "/original",
				ProjectGitOriginURL: "git@github.com:owner/home.git",
				EnvInfo:             EnvironmentInfo{WorkingDir: "/runtime", GitOriginURL: "git@github.com:owner/runtime.git"},
			},
			want: "git@github.com:owner/home.git",
		},
		{
			name: "legacy meta falls back to recorded runtime origin",
			meta: SessionMeta{
				EnvInfo: EnvironmentInfo{WorkingDir: "/original", GitOriginURL: "git@github.com:owner/legacy.git"},
			},
			want: "git@github.com:owner/legacy.git",
		},
		{
			name: "divergent runtime without home origin does not claim runtime repository",
			meta: SessionMeta{
				ProjectDir: "/original",
				EnvInfo:    EnvironmentInfo{WorkingDir: "/runtime", GitOriginURL: "git@github.com:owner/runtime.git"},
			},
			want: "",
		},
		{
			name: "worktree whose restore root is home keeps runtime origin",
			meta: SessionMeta{
				ProjectDir:          "/original",
				WorktreePath:        "/worktree",
				WorktreeRestoreRoot: "/original",
				EnvInfo:             EnvironmentInfo{WorkingDir: "/worktree", GitOriginURL: "git@github.com:owner/home.git"},
			},
			want: "git@github.com:owner/home.git",
		},
		{
			name: "worktree resumed into a different runtime does not claim runtime origin",
			meta: SessionMeta{
				ProjectDir:          "/original",
				WorktreePath:        "/worktree",
				WorktreeRestoreRoot: "/original",
				EnvInfo:             EnvironmentInfo{WorkingDir: "/runtime", GitOriginURL: "git@github.com:owner/runtime.git"},
			},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.meta.HomeGitOriginURL(); got != tc.want {
				t.Errorf("HomeGitOriginURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSessionMetaHomeGitBranch(t *testing.T) {
	cases := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{
			name: "runtime branch from a different repository is omitted",
			meta: SessionMeta{
				ProjectDir:          "/original",
				ProjectGitOriginURL: "git@github.com:owner/home.git",
				EnvInfo: EnvironmentInfo{
					WorkingDir:   "/runtime",
					GitBranch:    "topic",
					GitOriginURL: "git@github.com:owner/runtime.git",
				},
			},
			want: "",
		},
		{
			name: "branch from the same repository is preserved across checkouts",
			meta: SessionMeta{
				ProjectDir:          "/original",
				ProjectGitOriginURL: "git@github.com:owner/home.git",
				EnvInfo: EnvironmentInfo{
					WorkingDir:   "/runtime",
					GitBranch:    "topic",
					GitOriginURL: "https://github.com/owner/home.git",
				},
			},
			want: "topic",
		},
		{
			name: "runtime branch from a local repository with no origin is omitted",
			meta: SessionMeta{
				ProjectDir:          "/original",
				ProjectGitOriginURL: "git@github.com:owner/home.git",
				EnvInfo: EnvironmentInfo{
					WorkingDir: "/runtime",
					GitBranch:  "topic",
				},
			},
			want: "",
		},
		{
			name: "runtime branch without any origin is omitted outside home",
			meta: SessionMeta{
				ProjectDir: "/original",
				EnvInfo: EnvironmentInfo{
					WorkingDir: "/runtime",
					GitBranch:  "topic",
				},
			},
			want: "",
		},
		{
			name: "branch in the home checkout is preserved without origins",
			meta: SessionMeta{
				ProjectDir: "/original",
				EnvInfo:    EnvironmentInfo{WorkingDir: "/original", GitBranch: "main"},
			},
			want: "main",
		},
		{
			name: "branch in a linked worktree of home is preserved without origins",
			meta: SessionMeta{
				ProjectDir:          "/original",
				WorktreePath:        "/worktree",
				WorktreeRestoreRoot: "/original",
				EnvInfo:             EnvironmentInfo{WorkingDir: "/worktree", GitBranch: "lane"},
			},
			want: "lane",
		},
		{
			name: "legacy meta without project dir keeps runtime branch",
			meta: SessionMeta{
				EnvInfo: EnvironmentInfo{
					WorkingDir:   "/original",
					GitBranch:    "main",
					GitOriginURL: "git@github.com:owner/legacy.git",
				},
			},
			want: "main",
		},
		{
			name: "branch without a recorded repository is preserved",
			meta: SessionMeta{
				EnvInfo: EnvironmentInfo{WorkingDir: "/original", GitBranch: "main"},
			},
			want: "main",
		},
		{
			name: "empty branch stays empty",
			meta: SessionMeta{
				ProjectDir:          "/original",
				ProjectGitOriginURL: "git@github.com:owner/home.git",
				EnvInfo:             EnvironmentInfo{WorkingDir: "/original", GitOriginURL: "git@github.com:owner/home.git"},
			},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.meta.HomeGitBranch(); got != tc.want {
				t.Errorf("HomeGitBranch() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSessionMetaResumeWorkingDir(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	runtimeDir := filepath.Join(root, "runtime")
	worktree := filepath.Join(root, "worktree")
	restoreRoot := filepath.Join(root, "restore")
	for _, dir := range []string{home, runtimeDir, worktree, restoreRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name string
		meta SessionMeta
		want string
	}{
		{
			name: "saved runtime directory wins outside worktree",
			meta: SessionMeta{ProjectDir: home, EnvInfo: EnvironmentInfo{WorkingDir: runtimeDir}},
			want: runtimeDir,
		},
		{
			name: "missing runtime directory falls back to project home",
			meta: SessionMeta{ProjectDir: home, EnvInfo: EnvironmentInfo{WorkingDir: filepath.Join(root, "gone")}},
			want: home,
		},
		{
			name: "active worktree resumes at restore root",
			meta: SessionMeta{
				ProjectDir:          home,
				WorktreePath:        worktree,
				WorktreeRestoreRoot: restoreRoot,
				EnvInfo:             EnvironmentInfo{WorkingDir: worktree},
			},
			want: restoreRoot,
		},
		{
			name: "active worktree without restore root falls back to home",
			meta: SessionMeta{
				ProjectDir:   home,
				WorktreePath: worktree,
				EnvInfo:      EnvironmentInfo{WorkingDir: worktree},
			},
			want: home,
		},
		{
			name: "legacy session resumes at persisted working directory",
			meta: SessionMeta{EnvInfo: EnvironmentInfo{WorkingDir: runtimeDir}},
			want: runtimeDir,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.meta.ResumeWorkingDir(); got != tc.want {
				t.Errorf("ResumeWorkingDir() = %q, want %q", got, tc.want)
			}
		})
	}
}
