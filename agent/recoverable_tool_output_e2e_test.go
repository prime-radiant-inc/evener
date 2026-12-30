package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/llm"
)

func task7LocalSession(t *testing.T) (*Session, string) {
	t.Helper()
	workspace := t.TempDir()
	s, err := NewSession(
		newArtifactTestClient(),
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workspace),
		SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 1,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		},
	)
	if err != nil {
		t.Fatalf("new local session: %v", err)
	}
	t.Cleanup(s.Close)
	return s, workspace
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

func task7ExecTool(t *testing.T, s *Session, name string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	res := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "task7-" + name,
		Name:      name,
		Arguments: raw,
	}, "")
	if res.IsError {
		t.Fatalf("%s failed: %s", name, res.Output)
	}
	return res
}

func task7ExecutedToolStarts(s *Session, toolName string) int {
	count := 0
	for {
		select {
		case event := <-s.Events():
			if event.Kind != events.EventToolCallStart {
				continue
			}
			data, ok := event.Data.(events.ToolCallStartData)
			if ok && data.ToolName == toolName {
				count++
			}
		default:
			return count
		}
	}
}

func TestRecoverableGrepReceiptReplayEndToEnd(t *testing.T) {
	t.Parallel()
	s, workspace := task7LocalSession(t)
	const pattern = `RECOVER_[0-9]{3}`
	const matchCount = 70
	const lastMatch = "RECOVER_069"
	// Padding pushes the output past the registry character cap, the limit a
	// raised max_results cannot lift.
	pad := strings.Repeat("p", 40)
	var fixture strings.Builder
	for i := range matchCount {
		for before := range 3 {
			fmt.Fprintf(&fixture, "before-%03d-%d-%s\n", i, before, pad)
		}
		fmt.Fprintf(&fixture, "RECOVER_%03d\n", i)
		for after := range 3 {
			fmt.Fprintf(&fixture, "after-%03d-%d-%s\n", i, after, pad)
		}
	}
	path := filepath.Join(workspace, "recoverable-grep.txt")
	if err := os.WriteFile(path, []byte(fixture.String()), 0o600); err != nil {
		t.Fatalf("write grep fixture: %v", err)
	}

	grep := task7ExecTool(t, s, "grep", map[string]any{
		"pattern":          pattern,
		"path":             "recoverable-grep.txt",
		"output_mode":      "content",
		"context_lines":    3,
		"case_insensitive": false,
		"max_results":      1000,
	})
	if !grep.Truncated {
		t.Fatalf("grep was not generically truncated; output lines=%d", strings.Count(grep.Output, "\n")+1)
	}
	receiptPattern := regexp.MustCompile(`(artifact:[0-9a-f]{32})(?:[^0-9a-f]|$)`)
	if matches := receiptPattern.FindAllStringSubmatch("artifact:"+strings.Repeat("a", 33), -1); len(matches) != 0 {
		t.Fatalf("receipt matcher accepted longer token: %#v", matches)
	}
	var receiptOccurrences []string
	for _, match := range receiptPattern.FindAllStringSubmatch(grep.Output, -1) {
		receiptOccurrences = append(receiptOccurrences, match[1])
	}
	receipts := uniqueStrings(receiptOccurrences)
	if len(receipts) != 1 {
		t.Fatalf("grep unique receipt count = %d from %d occurrences, want exactly one; output tail=%q", len(receipts), len(receiptOccurrences), grep.Output[max(0, len(grep.Output)-500):])
	}
	if strings.Contains(grep.Output, lastMatch) {
		t.Fatal("grep preview unexpectedly contains the match selected to prove replay of omitted output")
	}

	replayed := task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": receipts[0],
		"output_match":   pattern,
		"context_lines":  3,
	})
	if replayed.Truncated {
		t.Fatalf("artifact search was generically truncated: %s", replayed.Output)
	}
	var search liveRetainedSearch
	if err := json.Unmarshal(toolResultJSON(replayed), &search); err != nil {
		t.Fatalf("decode artifact replay: %v (output: %s)", err, replayed.Output)
	}
	if !search.SearchComplete || search.Continuation != nil {
		t.Fatalf("artifact replay incomplete: %+v", search)
	}
	if len(search.Matches) != matchCount {
		t.Fatalf("artifact replay matches = %d, want %d", len(search.Matches), matchCount)
	}
	for i, match := range search.Matches {
		firstLine := i*7 + 1
		wantLine := fmt.Sprintf("%d:RECOVER_%03d", firstLine+3, i)
		wantBefore := []string{
			fmt.Sprintf("%d-before-%03d-0-%s", firstLine, i, pad),
			fmt.Sprintf("%d-before-%03d-1-%s", firstLine+1, i, pad),
			fmt.Sprintf("%d-before-%03d-2-%s", firstLine+2, i, pad),
		}
		wantAfter := []string{
			fmt.Sprintf("%d-after-%03d-0-%s", firstLine+4, i, pad),
			fmt.Sprintf("%d-after-%03d-1-%s", firstLine+5, i, pad),
			fmt.Sprintf("%d-after-%03d-2-%s", firstLine+6, i, pad),
		}
		if match.Line != wantLine || !slices.Equal(match.Before, wantBefore) || !slices.Equal(match.After, wantAfter) {
			t.Fatalf("match %d = %+v, want line %q before %v after %v", i, match, wantLine, wantBefore, wantAfter)
		}
	}
	if search.Matches[matchCount-1].Line != fmt.Sprintf("%d:%s", (matchCount-1)*7+4, lastMatch) {
		t.Fatalf("omitted grep match was not recovered: last=%+v", search.Matches[matchCount-1])
	}
	if got := task7ExecutedToolStarts(s, "grep"); got != 1 {
		t.Fatalf("executed grep calls = %d, want exactly one after artifact replay", got)
	}
}

func task7RunningOutput(t *testing.T, s *Session, jobID string) *jobstore.OutputStore {
	t.Helper()
	s.jobManager.mu.Lock()
	run := s.jobManager.running[jobID]
	s.jobManager.mu.Unlock()
	if run == nil || run.output == nil {
		t.Fatalf("running job %q has no live output store", jobID)
	}
	return run.output
}

// task7AwaitOutputBytes polls OutputStore.Len rather than awaiting a signal
// because jobstore.OutputStore emits no "bytes appended" event of its own: the
// only production notification path for new job output is the output_match
// watch matcher (feedJobOutputWithProvenance), which fires on a
// regex match against content, not on reaching an exact lifetime byte count.
// Rigging a watch here to stand in for a byte-count wait would test the watch
// subsystem instead of the output store, so this stays a bounded poll per
// docs/developing-evener/testing.md's condition-watching fallback.
func task7AwaitOutputBytes(t *testing.T, output *jobstore.OutputStore, want int64) {
	t.Helper()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if got := output.Len(); got >= want {
			if got != want {
				t.Fatalf("output bytes = %d, want exactly %d", got, want)
			}
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("output bytes = %d, want %d", output.Len(), want)
		case <-tick.C:
		}
	}
}

type liveRetainedPage struct {
	JobStatus    string                       `json:"job_status"`
	Page         retainedoutput.Page          `json:"page"`
	Continuation *retainedoutput.Continuation `json:"continuation"`
}

type liveRetainedSearch struct {
	retainedoutput.SearchEnvelope
	JobStatus string `json:"job_status"`
}

func task7DecodeRetainedPage(t *testing.T, res tool.ExecResult) liveRetainedPage {
	t.Helper()
	var page liveRetainedPage
	if err := json.Unmarshal(toolResultJSON(res), &page); err != nil {
		t.Fatalf("decode retained page: %v (output: %s)", err, res.Output)
	}
	return page
}

func TestRecoverableRunningJobEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted running-job fixture uses POSIX shell syntax")
	}
	s, dir := task7LocalSession(t)
	initialPath := filepath.Join(dir, "initial")
	appendRelease := filepath.Join(dir, "append-release")
	exitRelease := filepath.Join(dir, "exit-release")
	const priorMatch = "needle complete\n"
	initial := priorMatch + strings.Repeat("x", retainedoutput.PageBytes-len(priorMatch)) + "before\nneedle"
	const appended = " complete\n"
	partialLineStart := int64(retainedoutput.PageBytes + len("before\n"))
	if err := os.WriteFile(initialPath, []byte(initial), 0o600); err != nil {
		t.Fatalf("write initial output: %v", err)
	}
	command := "cat " + shellquote.Literal(initialPath) +
		"; while [ ! -e " + shellquote.Literal(appendRelease) + " ]; do sleep 0.01; done" +
		"; printf ' complete\\n'" +
		"; while [ ! -e " + shellquote.Literal(exitRelease) + " ]; do sleep 0.01; done"
	startedRes := task7ExecTool(t, s, "shell", map[string]any{"command": command, "mode": "background"})
	var started struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(startedRes), &started); err != nil || started.JobID == "" {
		t.Fatalf("decode started job: job=%q err=%v output=%s", started.JobID, err, startedRes.Output)
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(started.JobID)
		waitForShellDone(t, s.jobManager, started.JobID)
	})
	output := task7RunningOutput(t, s, started.JobID)
	task7AwaitOutputBytes(t, output, int64(len(initial)))

	ref := "job:" + started.JobID
	first := task7DecodeRetainedPage(t, task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"offset_bytes":   0,
	}))
	if first.JobStatus != "running" || first.Page.Data != initial[:retainedoutput.PageBytes] || first.Continuation == nil || first.Continuation.OffsetBytes != retainedoutput.PageBytes {
		t.Fatalf("first running page = %+v", first)
	}
	continuation := first.Continuation.OffsetBytes

	deferredRes := task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"output_match":   "^needle complete$",
	})
	var deferred liveRetainedSearch
	if err := json.Unmarshal(toolResultJSON(deferredRes), &deferred); err != nil {
		t.Fatalf("decode deferred search: %v", err)
	}
	if deferred.JobStatus != "running" || deferred.OffsetBytes != 0 || deferred.TotalBytes != int64(len(initial)) ||
		!deferred.SearchComplete || len(deferred.Matches) != 1 || deferred.Matches[0].Line != "needle complete" ||
		deferred.Matches[0].LineStartByte != 0 || deferred.Continuation == nil || deferred.Continuation.OffsetBytes != partialLineStart {
		t.Fatalf("partial-line search was not deferred: %+v", deferred)
	}
	searchContinuation := deferred.Continuation.OffsetBytes

	if err := os.WriteFile(appendRelease, nil, 0o600); err != nil {
		t.Fatalf("release append: %v", err)
	}
	task7AwaitOutputBytes(t, output, int64(len(initial)+len(appended)))
	second := task7DecodeRetainedPage(t, task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"offset_bytes":   continuation,
	}))
	if second.JobStatus != "running" || second.Page.OffsetBytes != continuation || second.Page.TotalBytes != int64(len(initial)+len(appended)) ||
		second.Page.Data != initial[continuation:]+appended || second.Continuation != nil {
		t.Fatalf("continued page = %+v, want exact appended suffix", second)
	}
	if reconstructed := first.Page.Data + second.Page.Data; reconstructed != initial+appended {
		t.Fatalf("page reconstruction differs at byte stream boundary: got %d bytes want %d", len(reconstructed), len(initial)+len(appended))
	}

	completedLineRes := task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"output_match":   "^needle complete$",
		"offset_bytes":   searchContinuation,
	})
	var completedLine liveRetainedSearch
	if err := json.Unmarshal(toolResultJSON(completedLineRes), &completedLine); err != nil {
		t.Fatalf("decode completed-line search: %v", err)
	}
	if completedLine.JobStatus != "running" || completedLine.OffsetBytes != partialLineStart ||
		completedLine.TotalBytes != int64(len(initial)+len(appended)) || !completedLine.SearchComplete || completedLine.Continuation != nil ||
		len(completedLine.Matches) != 1 || completedLine.Matches[0].Line != "needle complete" ||
		completedLine.Matches[0].LineStartByte != partialLineStart {
		t.Fatalf("completed partial line was not evaluated exactly once: %+v", completedLine)
	}
	if status := readJobStatus(t, s, started.JobID); status.Status != "running" {
		t.Fatalf("job_status before exit = %+v, want running", status)
	}

	if err := os.WriteFile(exitRelease, nil, 0o600); err != nil {
		t.Fatalf("release exit: %v", err)
	}
	waitForShellDone(t, s.jobManager, started.JobID)
	if status := readJobStatus(t, s, started.JobID); status.Status != "completed" {
		t.Fatalf("job_status after exit = %+v, want completed", status)
	}
	terminal := task7DecodeRetainedPage(t, task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"offset_bytes":   int64(len(initial) + len(appended)),
	}))
	if terminal.JobStatus != "terminal" || terminal.Page.OffsetBytes != int64(len(initial)+len(appended)) ||
		terminal.Page.TotalBytes != int64(len(initial)+len(appended)) || terminal.Page.BytesReturned != 0 ||
		terminal.Page.Data != "" || terminal.Continuation != nil {
		t.Fatalf("terminal EOF page = %+v", terminal)
	}
	if !slices.Equal([]string{first.JobStatus, second.JobStatus, terminal.JobStatus}, []string{"running", "running", "terminal"}) {
		t.Fatalf("dishonest retained status transition: %q -> %q -> %q", first.JobStatus, second.JobStatus, terminal.JobStatus)
	}
}
