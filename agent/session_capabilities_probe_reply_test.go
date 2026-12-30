package agent

import "testing"

// A probe reply that never answers the git question leaves git unprobed, so
// nothing is concluded about the repository's configuration.
func TestParseGitProbeWithoutAGitAnswerLeavesGitUnprobed(t *testing.T) {
	t.Parallel()
	for _, reply := range []string{"", "other=ok\n"} {
		if p := parseGitProbe(reply); p.gitProbed || p.gitConfigReads {
			t.Fatalf("parseGitProbe(%q) = %+v, want git unprobed", reply, p)
		}
	}
}
