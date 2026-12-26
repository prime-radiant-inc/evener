package sandbox

import (
	"path/filepath"
	"slices"
	"testing"
)

// TestEnvFloorIgnoresRelativeKubeconfigEntries: a relative KUBECONFIG entry
// resolves inside the worktree and so is no external cluster config; only an
// absolute entry outside every granted root drops the variable.
func TestEnvFloorIgnoresRelativeKubeconfigEntries(t *testing.T) {
	t.Parallel()
	work := filepath.Join(string(filepath.Separator), "work", "proj")
	policy := ResolvedPolicy{Mode: ModeRestricted, Git: GitLayout{WorktreeRoot: work}}
	sep := string(filepath.ListSeparator)
	for name, tc := range map[string]struct {
		value string
		kept  bool
	}{
		"relative alone":                  {"rel/kubeconfig", true},
		"relative beside in-scope":        {"rel/kubeconfig" + sep + filepath.Join(work, "kubeconfig"), true},
		"empty entry beside in-scope":     {sep + filepath.Join(work, "kubeconfig"), true},
		"relative beside external":        {"rel/kubeconfig" + sep + filepath.Join(string(filepath.Separator), "elsewhere", "kc"), false},
		"external beside relative (last)": {filepath.Join(string(filepath.Separator), "elsewhere", "kc") + sep + "rel/kubeconfig", false},
	} {
		out := ApplyEnvFloor([]string{"KUBECONFIG=" + tc.value}, policy, SessionDirs{}, "")
		_, present := envValue(out, "KUBECONFIG")
		if present != tc.kept {
			t.Errorf("%s: KUBECONFIG kept = %v, want %v (%v)", name, present, tc.kept, out)
		}
	}
}

// TestEnvFloorResultDoesNotAliasItsInput: writing to the floored environment
// never changes the caller's slice.
func TestEnvFloorResultDoesNotAliasItsInput(t *testing.T) {
	t.Parallel()
	input := []string{"KEEP=1", "SSH_AUTH_SOCK=/agent.sock", "ALSO=2"}
	before := slices.Clone(input)
	out := ApplyEnvFloor(input, ResolvedPolicy{Mode: ModeRestricted}, SessionDirs{}, "")
	for i := range out {
		out[i] = "MUTATED=1"
	}
	if !slices.Equal(input, before) {
		t.Errorf("mutating the floored environment changed the input: %v", input)
	}
}
