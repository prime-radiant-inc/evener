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
		"retains the output for `read_transcript(transcript_ref=\"job:<job_id>\", output_match=..., context_lines=N)`",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("rendered system prompt missing %q", want)
		}
	}
}

// A session whose registry does not serve read_transcript must not be told
// to call it (the steering-tool-gate ruling): the shell bullet keeps the
// run-bare discipline on the bounded digest alone and names no tool the
// session cannot call.
func TestSystemPromptShellBulletOmitsReadTranscriptWhenAbsent(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{MaxSubagentDepth: 1}))
	sess.reg.Remove("read_transcript")
	prompt, _, _ := sess.renderSystemPrompt(sess.env)
	if !strings.Contains(prompt, "run tests/linters bare rather than piping to `head`/`tail`") {
		t.Fatalf("shell bullet must keep the run-bare discipline:\n%s", prompt)
	}
	if strings.Contains(prompt, "read_transcript") {
		t.Fatalf("shell bullet must not name a tool the session cannot call:\n%s", prompt)
	}
}

// A code-mode-only session serves read_transcript only nested inside
// run_code's tools.* bridge; the direct interface rejects a plain call, so
// the bullet must route the reader through run_code instead of teaching a
// direct call the session will refuse.
func TestSystemPromptShellBulletRoutesNestedReaderThroughRunCode(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	prompt, _, _ := sess.renderSystemPrompt(sess.env)
	if !strings.Contains(prompt, "run tests/linters bare rather than piping to `head`/`tail`") {
		t.Fatalf("shell bullet must keep the run-bare discipline:\n%s", prompt)
	}
	if strings.Contains(prompt, "read_transcript(output_match=..., context_lines=N)") {
		t.Fatalf("the bullet must not teach a direct call a code-mode-only session rejects:\n%s", prompt)
	}
	if !strings.Contains(prompt, "tools.read_transcript") {
		t.Errorf("the bullet must route the nested reader through run_code:\n%s", prompt)
	}
}
