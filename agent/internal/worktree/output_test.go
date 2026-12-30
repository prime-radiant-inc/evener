package worktree

import "testing"

// OutputIsParsed classifies a command's stdout as records a truncated capture
// must refuse, versus progress diagnostic whose completed mutation stays
// successful.
func TestOutputIsParsed(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{"empty", nil, true},
		{"worktree without subcommand", []string{"worktree"}, true},
		{"worktree list", []string{"worktree", "list", "--porcelain"}, true},
		{"worktree add", []string{"worktree", "add", "/p"}, false},
		{"worktree remove", []string{"worktree", "remove", "/p"}, false},
		{"worktree prune", []string{"worktree", "prune"}, false},
		{"worktree lock", []string{"worktree", "lock", "/p"}, false},
		{"worktree unlock", []string{"worktree", "unlock", "/p"}, false},
		{"worktree move", []string{"worktree", "move", "/p", "/q"}, false},
		{"worktree repair", []string{"worktree", "repair"}, false},
		{"branch list", []string{"branch", "--list"}, true},
		{"branch delete short", []string{"branch", "-d", "x"}, false},
		{"branch delete force", []string{"branch", "-D", "x"}, false},
		{"branch delete long", []string{"branch", "--delete", "x"}, false},
		{"branch move short", []string{"branch", "-m", "x"}, false},
		{"branch move force", []string{"branch", "-M", "x"}, false},
		{"branch move long", []string{"branch", "--move", "x"}, false},
		{"branch copy short", []string{"branch", "-c", "x"}, false},
		{"branch copy force", []string{"branch", "-C", "x"}, false},
		{"branch copy long", []string{"branch", "--copy", "x"}, false},
		{"unknown command defaults parsed", []string{"status", "--porcelain"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := OutputIsParsed(tc.args); got != tc.want {
				t.Fatalf("OutputIsParsed(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}
