package agent

import (
	"strings"
	"testing"
)

// The shell guidance bullet teaches run-bare discipline: a shell pipe
// through head/tail discards failure lines before the model can search
// them, while Evener's bounded digest plus read_transcript(output_match=...)
// retrieval already bounds what enters context. The old bullet's opening
// phrase is the precondition proving the bullet rendered at all.
func TestSystemPromptShellBulletTeachesRunBare(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{MaxSubagentDepth: 1}))
	prompt, _, _ := sess.renderSystemPrompt(sess.env)
	if !strings.Contains(prompt, "concise shell one-liners") {
		t.Fatalf("rendered system prompt missing the shell bullet entirely")
	}
	for _, want := range []string{
		"run tests/linters bare rather than piping to `head`/`tail`",
		"retains the output for `read_transcript(output_match=..., context_lines=N)`",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("rendered system prompt missing %q", want)
		}
	}
}
