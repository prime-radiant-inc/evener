package agent

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

// A delegate's worktree report says "unchanged" only when disposing the lane
// could lose nothing: no commits past the base and nothing modified, staged or
// untracked. Ignored files do not count.
func TestDelegateWorktreeReport_Unchanged(t *testing.T) {
	t.Parallel()
	write := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		work func(t *testing.T, r *wtRepo, lanePath, baseSHA string)
		want bool
	}{
		{name: "no work", want: true},
		{name: "ignored files only", want: true, work: func(t *testing.T, r *wtRepo, lanePath, _ string) {
			if err := os.MkdirAll(filepath.Join(r.mainRoot, ".git", "info"), 0o700); err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(r.mainRoot, ".git", "info", "exclude"), "*.ignored\n")
			write(t, filepath.Join(lanePath, "build.ignored"), "output")
		}},
		{name: "untracked file", work: func(t *testing.T, _ *wtRepo, lanePath, _ string) {
			write(t, filepath.Join(lanePath, "notes"), "keep me")
		}},
		{name: "commit", work: func(t *testing.T, _ *wtRepo, lanePath, _ string) {
			commitStableLaneChange(t, lanePath)
		}},
		{name: "commit on the branch with the base checked out", work: func(t *testing.T, _ *wtRepo, lanePath, baseSHA string) {
			commitStableLaneChange(t, lanePath)
			wtGit(t, lanePath, "checkout", "--detach", baseSHA)
		}},
		{name: "commit only a detached HEAD holds", work: func(t *testing.T, _ *wtRepo, lanePath, _ string) {
			wtGit(t, lanePath, "checkout", "--detach")
			commitStableLaneChange(t, lanePath)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lanePath, baseSHA := r.seedStableIsolationLane(t)
			if tc.work != nil {
				tc.work(t, r, lanePath, baseSHA)
			}
			report := r.s.inspectDelegateWorktree(id)
			if report == nil {
				t.Fatal("no worktree report")
			}
			if report.Unchanged != tc.want {
				t.Errorf("Unchanged = %t, want %t (report %+v)", report.Unchanged, tc.want, report)
			}
			if !worktree.CheckoutPresent(lanePath) {
				t.Error("reporting removed the lane")
			}
		})
	}
}
