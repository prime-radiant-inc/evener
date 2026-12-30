package agent

import (
	"strings"
	"testing"
)

// TestGitStatusPromptStructure checks that the rendered <git> block includes
// branch metadata and includes/omits status counts according to
// promptData.GitStatusUnknown.
func TestGitStatusPromptStructure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		unknown bool
	}{
		{"status-known", false},
		{"status-unknown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data := promptData{IsGitRepo: true, GitBranch: "main", GitModifiedFiles: 3, GitUntrackedFiles: 2, GitStatusUnknown: tc.unknown}
			out, err := executeSystemPromptTemplate(data)
			if err != nil {
				t.Fatal(err)
			}
			frag := gitFragment(out)
			if !strings.HasPrefix(frag, "<git>") || !strings.HasSuffix(frag, "</git>") {
				t.Fatalf("missing <git> wrapper:\n%s", frag)
			}
			if !strings.Contains(frag, "Branch: main") {
				t.Fatalf("missing branch data:\n%s", frag)
			}
			hasCounts := strings.Contains(frag, "Modified files: 3") && strings.Contains(frag, "Untracked files: 2")
			if hasCounts == tc.unknown {
				t.Fatalf("status counts present=%v, want %v:\n%s", hasCounts, !tc.unknown, frag)
			}
		})
	}
}

// TestGitSnapshotFailurePromptStructure checks that a failed git probe renders
// a distinct <git> block without claiming a non-repo state, and still emits
// captured branch/count/commit fields when present.
func TestGitSnapshotFailurePromptStructure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		data   promptData
		inRepo bool
	}{
		{
			name: "probe-failed-not-in-repo",
			data: promptData{GitSnapshotFailed: true},
		},
		{
			name:   "probe-failed-in-repo",
			inRepo: true,
			data: promptData{
				GitSnapshotFailed:     true,
				IsGitRepo:             true,
				GitBranch:             "main",
				GitModifiedFiles:      3,
				GitUntrackedFiles:     2,
				GitRecentCommitTitles: []string{"abc first"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := executeSystemPromptTemplate(tc.data)
			if err != nil {
				t.Fatal(err)
			}
			frag := gitFragment(out)
			if !strings.HasPrefix(frag, "<git>") || !strings.HasSuffix(frag, "</git>") {
				t.Fatalf("missing <git> wrapper:\n%s", frag)
			}
			baselineData := tc.data
			baselineData.GitSnapshotFailed = false
			baselineOut, err := executeSystemPromptTemplate(baselineData)
			if err != nil {
				t.Fatal(err)
			}
			if frag == gitFragment(baselineOut) {
				t.Fatalf("failed probe rendered identically to non-failed baseline:\n%s", frag)
			}
			if tc.inRepo {
				for _, want := range []string{"Branch: main", "Modified files: 3", "Untracked files: 2", "- abc first"} {
					if !strings.Contains(frag, want) {
						t.Fatalf("missing %q in failed in-repo git block:\n%s", want, frag)
					}
				}
			} else if strings.Contains(frag, "Branch:") || strings.Contains(frag, "Modified files:") {
				t.Fatalf("unexpected repo fields in failed non-repo git block:\n%s", frag)
			}
		})
	}
}

// gitFragment returns the rendered prompt's <git> block.
func gitFragment(prompt string) string {
	if i := strings.Index(prompt, "<git>"); i >= 0 {
		if j := strings.Index(prompt[i:], "</git>"); j >= 0 {
			return prompt[i : i+j+len("</git>")]
		}
	}
	return prompt
}
