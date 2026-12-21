package agent

import (
	"os"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func TestRecordPaths_ProjectDirOwnsIdentityWithoutRuntimeFallthrough(t *testing.T) {
	const (
		projectHome = "/home/project"
		restoreRoot = "/home/project"
		otherRoot   = "/home/other"
		lane        = "/state/worktrees/project/lane"
		runtimeDir  = "/runtime/checkout"
	)
	tests := []struct {
		name string
		meta schema.SessionMeta
		want []string
	}{
		{
			name: "project home omits unrelated runtime checkout",
			meta: func() schema.SessionMeta {
				m := schema.SessionMeta{ProjectDir: " " + projectHome + " "}
				m.EnvInfo.WorkingDir = runtimeDir
				return m
			}(),
			want: []string{projectHome},
		},
		{
			name: "worktree lane with restore root at project home",
			meta: func() schema.SessionMeta {
				m := schema.SessionMeta{ProjectDir: projectHome, WorktreeRestoreRoot: restoreRoot, WorktreePath: lane}
				m.EnvInfo.WorkingDir = runtimeDir
				return m
			}(),
			want: []string{projectHome, lane},
		},
		{
			name: "worktree lane without restore root",
			meta: func() schema.SessionMeta {
				m := schema.SessionMeta{ProjectDir: projectHome, WorktreePath: lane}
				m.EnvInfo.WorkingDir = runtimeDir
				return m
			}(),
			want: []string{projectHome, lane},
		},
		{
			name: "worktree lane rooted elsewhere",
			meta: func() schema.SessionMeta {
				m := schema.SessionMeta{ProjectDir: projectHome, WorktreeRestoreRoot: otherRoot, WorktreePath: lane}
				m.EnvInfo.WorkingDir = runtimeDir
				return m
			}(),
			want: []string{projectHome},
		},
		{
			name: "legacy worktree keeps restore root, lane, runtime order",
			meta: func() schema.SessionMeta {
				m := schema.SessionMeta{WorktreeRestoreRoot: restoreRoot, WorktreePath: lane}
				m.EnvInfo.WorkingDir = runtimeDir
				return m
			}(),
			want: []string{restoreRoot, lane, runtimeDir},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := recordPaths(tc.meta); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("recordPaths() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFind_ProjectName_DeletedProjectHomeDoesNotFallThroughToRuntimeCheckout(t *testing.T) {
	home := newNamedCheckout(t, "original-project")
	runtimeCheckout := newNamedCheckout(t, "runtime-checkout")
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	bucket := t.TempDir()
	meta := schema.SessionMeta{ID: identifier.MustNewSessionID(), ProjectDir: home}
	meta.EnvInfo.WorkingDir = runtimeCheckout

	if got, want := projectName(meta, bucket), "original-project"; got != want {
		t.Fatalf("projectName() = %q, want deleted home %q, not the surviving runtime checkout", got, want)
	}
	resolver := newProjectNameResolver()
	if checkout, projectID, ok, _ := resolver.projectRecord(meta, bucket); ok {
		t.Fatalf("projectRecord() = (%q, %q, true), want no runtime project identity", checkout, projectID)
	}
}
