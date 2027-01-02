package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/htmlapps"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/conversation/branch"
	"primeradiant.com/evener/agent/internal/modelavailability"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/shorthash"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/providers/anthropic"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

// toolWireFixturePath is the committed corpus both clients read.
const toolWireFixturePath = "testdata/toolwire/calls.json"

// toolWireCwd is the fixed path the temp workspace is recorded as.
const toolWireCwd = "/home/jesse/git/evener"

// toolWireAnswers is the user's reply to call_ask_user, choosing its
// recommended option. It is a hand-written constant: the [answers] composer
// lives only in the TypeScript clients (appwire-client's composeAskAnswers),
// so askUserCorpus.test.ts pins that this string is what it composes.
const toolWireAnswers = "[answers]\n1. [Deploy] → \"Ship tonight\""

// toolWireEarlierSession is the earlier session in the project's state bucket.
const toolWireEarlierSession = "02wMz5Txv5aIxgf9yVdd0N"

// toolWireCurrentSession is the id the recording session is recorded as.
const toolWireCurrentSession = "02wMz5TxvEMoJEDTDGOTil"

type toolWireCall struct {
	id   string
	tool string
	note string
	args map[string]any
	// output is the recorded result for a tool that can't run here; empty
	// means the tool runs for real.
	output string
	// normalize makes a real result the same on every machine and run; nil
	// records it as the tool returned it.
	normalize func(tool.ExecResult) tool.ExecResult
	// inRepo runs the call in a session rooted at a real git repository,
	// which manage_worktree needs, in place of the temp workspace's.
	inRepo bool
	// argsFrom builds the call's arguments from the results of the calls
	// before it, by call id and as each tool returned them, for an argument
	// only a run can know (an id a tool minted). Nil uses args.
	argsFrom func(earlier map[string]tool.ExecResult) map[string]any
	// foregroundWaitMS is how long a shell call waits in the foreground
	// before its command becomes a job; zero keeps the session's
	// toolWireForegroundWaitMS.
	foregroundWaitMS int
}

// toolWireForegroundWaitMS is every recorded shell call's foreground wait
// unless the call names its own: the session's ceiling (MaxCommandTimeoutMS),
// so a command that finishes in milliseconds on an idle machine still
// finishes in the foreground on a loaded one. A call that must become a job
// names a short wait of its own instead of sharing one with every command.
const toolWireForegroundWaitMS = 600_000

// execute runs the call on the session, with its own foreground wait when it
// names one.
func (c toolWireCall) execute(session *Session, env execenv.ExecutionEnvironment, args json.RawMessage) tool.ExecResult {
	if c.foregroundWaitMS > 0 {
		setToolWireForegroundWait(session, c.foregroundWaitMS)
		defer setToolWireForegroundWait(session, toolWireForegroundWaitMS)
	}
	return session.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: c.id, Name: c.tool, Arguments: args})
}

// setToolWireForegroundWait sets the wait the shell tool reads live from the
// session's config (toolDeps.cmdTimeouts).
func setToolWireForegroundWait(session *Session, ms int) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.cfg.DefaultCommandTimeoutMS = ms
}

// arguments is the call's arguments, given the results of the calls before
// it.
func (c toolWireCall) arguments(earlier map[string]tool.ExecResult) map[string]any {
	if c.argsFrom != nil {
		return c.argsFrom(earlier)
	}
	return c.args
}

// toolWireWorkspace writes the files the calls read, search and edit, and
// installs the skill use_skill activates. The workspace's path is resolved
// once, so the tools and the corpus's relocation read the same spelling (a
// macOS temp dir lives behind /private).
func toolWireWorkspace(t *testing.T) (string, *Session) {
	t.Helper()
	dir := testfs.CanonicalTempDir(t)
	files := map[string]string{
		"agent/tree.go":       "package agent\n\nfunc settle() {}\n",
		"agent/tree_test.go":  "package agent\n\nfunc settleForTest() {}\n",
		"agent/drain_test.go": "package agent\n",
		// A dotfile glob leaves out by default (call_glob_excluded).
		".notes/plan.md": "# Plan\n",
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeSkillMD(t, dir, "systematic-debugging",
		"---\nname: systematic-debugging\ndescription: Find the root cause first\n---\n# Systematic debugging\n\nFind the root cause first.\n")
	// The project's state bucket holds one earlier session, which the
	// transcript tools read and search.
	stateDir := transcripttest.NewBucket(t)
	transcripttest.SeedSessionSpec(t, stateDir, transcripttest.SessionSpec{
		ID:         toolWireEarlierSession,
		Name:       "Settle race in the tree",
		Model:      "gpt-5.2",
		WorkingDir: toolWireCwd,
		TurnCount:  1,
		UpdatedAt:  wireFixtureStart.Add(-24 * time.Hour),
	}, "The settle race comes from the drain running after settle reads the tree.")
	// Every shell call's foreground wait is the ceiling; only a call that
	// names its own wait (call_shell_timeout) waits less.
	s := newSession(t, withDir(dir), withConfig(SessionConfig{
		MaxSubagentDepth:        1,
		DefaultCommandTimeoutMS: toolWireForegroundWaitMS,
		AgentsDocPath:           filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
		StateDir:                stateDir,
	}))
	// A command can outlast its foreground wait before it has printed anything
	// on a loaded machine, so the wait ends only once there is output to record.
	jm := s.jobManager
	jm.shellBeforeBlockTimeoutDecision = func(*atomic.Bool) {
		testwait.Until(t, "output from the command whose foreground wait ended", func() bool {
			jm.mu.Lock()
			defer jm.mu.Unlock()
			for _, run := range jm.runs.All() {
				if run.Output.Len() > 0 {
					return true
				}
			}
			return false
		})
	}
	skillDir := filepath.Join(dir, "skills", "systematic-debugging")
	s.skills.Catalog().Entries["systematic-debugging"] = skill.Descriptor{
		CatalogName: "systematic-debugging",
		Controls:    skill.InvocationControls{UserInvocable: true},
		Meta: skill.SkillMeta{
			Name:        "systematic-debugging",
			Description: "Find the root cause first",
			Dir:         skillDir,
			SkillFile:   filepath.Join(skillDir, "SKILL.md"),
		},
	}
	return dir, s
}

// sortedOutput sorts a result's lines, for a tool whose order depends on the
// filesystem: glob orders by modification time and grep by its walk.
func sortedOutput(res tool.ExecResult) tool.ExecResult {
	lines := strings.Split(res.Output, "\n")
	slices.Sort(lines)
	res.Output = strings.Join(lines, "\n")
	return res
}

// nativeGrepForm writes a grep result the way execenv's Grep outputs, sorted:
// each path relative to the workspace root (#6176), no trailing newline.
func nativeGrepForm(dir, searched string) func(tool.ExecResult) tool.ExecResult {
	base := dir + string(filepath.Separator)
	return func(res tool.ExecResult) tool.ExecResult {
		lines := strings.Split(strings.TrimSuffix(res.Output, "\n"), "\n")
		for i, line := range lines {
			lines[i] = strings.TrimPrefix(line, base)
		}
		res.Output = strings.Join(lines, "\n")
		return sortedOutput(res)
	}
}

// withoutState leaves a result's tool state off, for a tool whose state
// changes every run.
func withoutState(res tool.ExecResult) tool.ExecResult {
	res.ToolState = nil
	return res
}

// A URL entry's id is minted per run and its added_at is the session clock;
// neither can be pinned. urls_add's output and state carry the id, and
// urls_remove's arguments and state repeat it, so the id is replaced once it
// is minted (toolWireURLID reads it from urls_add's result); added_at is
// fixed here.
var (
	toolWireURLID   = regexp.MustCompile(`\[id: ([0-9A-Za-z]{22})\]`)
	toolWireAddedAt = regexp.MustCompile(`"added_at":\d+`)
)

// withFixedURLClock records a urls_add result with the entry's added_at fixed.
func withFixedURLClock(res tool.ExecResult) tool.ExecResult {
	res.ToolState = toolWireAddedAt.ReplaceAll(res.ToolState, []byte(`"added_at":1000000000`))
	return res
}

// toolWireModelSnapshot gives the recording session a pageable model list: two
// verified choices and one provider whose enumeration failed, so the snapshot
// is not inline (model_list is registered) and its first page carries a
// continuation cursor.
func toolWireModelSnapshot(t *testing.T) modelavailability.Snapshot {
	t.Helper()
	return modelavailability.Capture(context.Background(),
		[]string{"openai", "router"}, "openai",
		func(_ context.Context, name string) ([]string, error) {
			if name == "openai" {
				return []string{"gpt-5.2", "gpt-5.3"}, nil
			}
			return nil, errors.New("router is unavailable")
		}, time.Second)
}

// A job's id is random, and a foreground wait's elapsed seconds vary.
var (
	// identifier.NewJobID: job_, the owner session's id, _, a 12-character suffix.
	toolWireJobID       = regexp.MustCompile(`job_[0-9A-Za-z]{22}_[0-9A-Za-z]{12}`)
	toolWireWatchID     = regexp.MustCompile(`watch_[0-9A-Za-z]{22}`)
	toolWireWaitElapsed = regexp.MustCompile(`the foreground wait ended after [\d.]+s`)
)

// The recording session lists itself among the project's sessions, with a
// random id, an update time of now, and a project named for its temp
// workspace.
var toolWireCurrentRow = regexp.MustCompile(`updated \d{4}-\d{2}-\d{2} \d{2}:\d{2} · project \S+ · current`)

// withFixedCurrentSession records a session listing with the recording
// session's row fixed: its id toolWireCurrentSession, updated at the
// fixture's start, in the project evener.
func withFixedCurrentSession(id string) func(tool.ExecResult) tool.ExecResult {
	return func(res tool.ExecResult) tool.ExecResult {
		res.Output = strings.ReplaceAll(res.Output, id, toolWireCurrentSession)
		res.Output = toolWireCurrentRow.ReplaceAllString(res.Output,
			"updated "+wireFixtureStart.UTC().Format("2006-01-02 15:04")+" · project evener · current")
		return res
	}
}

// The git repository the worktree calls run in is recorded as the project at
// toolWireCwd, with its state under toolWireStateDir and its one commit as
// toolWireHead.
const (
	toolWireStateDir    = "/home/jesse/.local/state/evener/projects/evener"
	toolWireHead        = "5e5f1c3a9b7d4e2f8a6c0b1d3e5f7a9c2b4d6e8f"
	toolWireRepoSession = "02wMz5TxvQfJ8vYb2Wc7Lh"
)

var (
	// A managed worktree's directory under the state dir is named for the
	// repository's temp path.
	toolWireWorktreeProject = regexp.MustCompile(`/worktrees/[^/"\s]+/`)
	toolWireAge             = regexp.MustCompile(`"age_seconds": [\d.]+`)
	toolWireCreatedAt       = regexp.MustCompile(`"created_at": "[^"]+"`)
)

// toolWireRepoRelocated rewrites the repository's paths, commit and session
// in text: a result, or a call's arguments (adopt names a path).
func toolWireRepoRelocated(repo *wtRepo, text string) string {
	out := toolWireWorktreeProject.ReplaceAllString(text, "/worktrees/evener/")
	out = strings.ReplaceAll(out, repo.stateDir, toolWireStateDir)
	out = strings.ReplaceAll(out, repo.mainRoot, toolWireCwd)
	out = strings.ReplaceAll(out, repo.head, toolWireHead)
	out = strings.ReplaceAll(out, repo.head[:12], toolWireHead[:12])
	return strings.ReplaceAll(out, repo.s.ID(), toolWireRepoSession)
}

// withFixedRepo records a manage_worktree result with the repository's
// paths, commit, session and clock fixed.
func withFixedRepo(repo *wtRepo) func(tool.ExecResult) tool.ExecResult {
	return func(res tool.ExecResult) tool.ExecResult {
		out := toolWireAge.ReplaceAllString(toolWireRepoRelocated(repo, res.Output), `"age_seconds": 1`)
		res.Output = toolWireCreatedAt.ReplaceAllString(out,
			`"created_at": "`+wireFixtureStart.UTC().Format(time.RFC3339)+`"`)
		return res
	}
}

// A task's created, updated and completed stamps are the store's clock.
var toolWireTimestamp = regexp.MustCompile(`"\d{4}-\d{2}-\d{2}T[\d:.]+(?:Z|[+-]\d{2}:\d{2})"`)

// withFixedTimes records a result whose state carries clock times with each
// one fixed at the fixture's start.
func withFixedTimes(res tool.ExecResult) tool.ExecResult {
	fixed, err := json.Marshal(wireFixtureStart.UTC())
	if err != nil {
		panic(err)
	}
	res.ToolState = toolWireTimestamp.ReplaceAll(res.ToolState, fixed)
	return res
}

// A job's clock: how long it ran and sat quiet, when it started and last
// moved, and job_list's local start time.
var (
	toolWireJobMs     = regexp.MustCompile(`"(running_for_ms|quiet_for_ms)":\d+`)
	toolWireJobAt     = regexp.MustCompile(`"(started_at|last_event_at)":"[^"]+"`)
	toolWireJobListAt = regexp.MustCompile(`started \d{4}-\d{2}-\d{2} \d{2}:\d{2}`)
	toolWireJobListMs = regexp.MustCompile(`\b(running_for_ms|quiet_for_ms) \d+`)
)

// withFixedJobClock records a job tool's result with the job fixed as
// withFixedJob fixes it, and its clock fixed at the fixture's start.
func withFixedJobClock(res tool.ExecResult) tool.ExecResult {
	res = withFixedJob(res)
	out := toolWireJobMs.ReplaceAllString(res.Output, `"$1":2000`)
	out = toolWireJobAt.ReplaceAllString(out, `"$1":"`+wireFixtureStart.UTC().Format(time.RFC3339)+`"`)
	out = toolWireJobListAt.ReplaceAllString(out, "started "+wireFixtureStart.UTC().Format("2006-01-02 15:04"))
	res.Output = toolWireJobListMs.ReplaceAllString(out, "$1 2000")
	return res
}

// jobTarget targets the job an earlier call's result names, failing the
// test when that result names none.
func jobTarget(t *testing.T, callID string) func(map[string]tool.ExecResult) map[string]any {
	return func(earlier map[string]tool.ExecResult) map[string]any {
		job := toolWireJobID.FindString(earlier[callID].Output)
		if job == "" {
			t.Fatalf("%s's result names no job: %q", callID, earlier[callID].Output)
		}
		return map[string]any{"job_id": job}
	}
}

// watchOperation runs a job_watch operation on the watch an earlier call's
// result names, failing the test when that result names none.
func watchOperation(t *testing.T, operation, callID string) func(map[string]tool.ExecResult) map[string]any {
	return func(earlier map[string]tool.ExecResult) map[string]any {
		watch := toolWireWatchID.FindString(earlier[callID].Output)
		if watch == "" {
			t.Fatalf("%s's result names no watch: %q", callID, earlier[callID].Output)
		}
		return map[string]any{"operation": operation, "watch_id": watch}
	}
}

// withFixedJob records a shell result whose command became a job: the
// wait's elapsed seconds fixed, and its state (which carries the elapsed
// milliseconds) left off. Its job id is fixed with every other in the items
// (toolWireIDsNumbered).
func withFixedJob(res tool.ExecResult) tool.ExecResult {
	res.Output = toolWireWaitElapsed.ReplaceAllString(res.Output, "the foreground wait ended after 2s")
	return withoutState(res)
}

// toolWireIDsNumbered fixes each distinct id the pattern matches in text as
// <kind>_fixture_1, <kind>_fixture_2, … in the order the ids first appear,
// so two jobs (or watches) stay two.
func toolWireIDsNumbered(text string, pattern *regexp.Regexp, kind string) string {
	numbers := map[string]string{}
	return pattern.ReplaceAllStringFunc(text, func(id string) string {
		if fixed, ok := numbers[id]; ok {
			return fixed
		}
		fixed := fmt.Sprintf("%s_fixture_%d", kind, len(numbers)+1)
		numbers[id] = fixed
		return fixed
	})
}

// withFixedJobList records job_list's listing with its clock fixed and its
// rows in a stable order: the tool orders them by activity time, which ties
// for jobs started together and breaks the tie at random. Rows sort by their
// text with the random ids left out.
func withFixedJobList(res tool.ExecResult) tool.ExecResult {
	res = withFixedJobClock(res)
	lines := strings.Split(res.Output, "\n")
	end := 1
	for end < len(lines) && lines[end] != "" {
		end++
	}
	rows := lines[1:end]
	sort.SliceStable(rows, func(i, j int) bool {
		return toolWireJobID.ReplaceAllString(rows[i], "") < toolWireJobID.ReplaceAllString(rows[j], "")
	})
	res.Output = strings.Join(lines, "\n")
	return res
}

func TestToolCallWireFixtures(t *testing.T) {
	t.Parallel()
	dir, s := toolWireWorkspace(t)
	// The session's model list is pageable: two verified choices and a failed
	// provider, so its pages carry a cursor to record.
	snapshot := toolWireModelSnapshot(t)
	s.modelSnapshot = &snapshot
	// The ids the recording mints that a corpus cannot pin: the URL entry's id
	// and the model list's cursor token. Each is replaced in the items once its
	// call has run.
	var recordedURLID, recordedModelCursor string
	repo := newWorktreeRepo(t)
	// A worktree git made itself under the managed root, with no evener
	// record of it, for manage_worktree adopt.
	lane := repo.addUnmanagedWorktreeFixture(t, "lane", "lane")

	webFetch, err := json.Marshal(map[string]any{
		"answer":       "The release notes list three fixes to the tree settle pass.",
		"raw_file":     "/tmp/evener/web/release-notes.html",
		"url":          "https://example.com/release-notes",
		"content_type": "text/html",
		"size_bytes":   48213,
	})
	if err != nil {
		t.Fatalf("web_fetch output: %v", err)
	}
	patch := "*** Begin Patch\n*** Update File: agent/tree.go\n@@\n func settle() {\n+\tlog()\n*** Add File: agent/tree_drain.go\n+package agent\n*** End Patch"

	// In order: each call runs against the workspace the calls before it left.
	calls := []toolWireCall{
		{
			id: "call_read_file", tool: "read_file",
			note: "A whole-file read: the output numbers each line.",
			args: map[string]any{"file_path": "agent/tree.go"},
		},
		{
			id: "call_read_file_range", tool: "read_file",
			note: "A read with an offset and a limit.",
			args: map[string]any{"file_path": "agent/tree.go", "offset": 2, "limit": 2},
		},
		{
			id: "call_grep", tool: "grep",
			note:      "A search in a path, filtered by a glob: one path:line:text line per hit (sorted, in the native fallback's form).",
			args:      map[string]any{"pattern": "func settle", "path": "agent", "glob_filter": "*.go"},
			normalize: nativeGrepForm(dir, "agent"),
		},
		{
			id: "call_grep_capped", tool: "grep",
			note: "A search of one file cut at max_results: its first hit, then after a blank line a note saying the result was truncated.",
			args: map[string]any{"pattern": "package|func", "path": "agent/tree.go", "max_results": 1},
		},
		{
			id: "call_glob", tool: "glob",
			note:      "A glob match: one path per match (sorted here).",
			args:      map[string]any{"pattern": "agent/**/*_test.go"},
			normalize: sortedOutput,
		},
		{
			id: "call_glob_excluded", tool: "glob",
			note: "A glob whose only match is a dotfile: no paths, then after a blank line a note saying how many it left out.",
			args: map[string]any{"pattern": "**/plan.md"},
		},
		{
			id: "call_list_dir", tool: "list_dir",
			note: "A directory listing: one name and size per entry, then a blank line and the entry count.",
			args: map[string]any{"path": "agent"},
		},
		{
			id: "call_list_dir_empty", tool: "list_dir",
			note: "An empty directory: the count alone.",
			args: map[string]any{"path": "empty"},
		},
		{
			id: "call_list_dir_page", tool: "list_dir",
			note: "A page of a longer listing, paged with the tool's own limit (its default page is 1000 entries): the footer says how many entries were returned, where the next page starts, and where the budgeted walk stopped.",
			args: map[string]any{"path": "agent", "limit": 2},
		},
		{
			id: "call_edit_file", tool: "edit_file",
			note: "One replacement in one file.",
			args: map[string]any{"file_path": "agent/tree.go", "edits": []any{map[string]any{"old_string": "func settle() {}\n", "new_string": "func settle() {\n\tdrain()\n}\n"}}},
		},
		{
			id: "call_write_file", tool: "write_file",
			note: "A new file written whole.",
			args: map[string]any{"file_path": "agent/tree_order.go", "content": "package agent\n"},
		},
		{
			id: "call_apply_patch", tool: "apply_patch",
			note: "A v4a patch updating one file and adding another.",
			args: map[string]any{"patch": patch},
		},
		{
			id: "call_shell", tool: "shell",
			note: "A command run from the session's own directory, prefixed with cd to it: the output ends with its exit code.",
			args: map[string]any{"command": "cd " + dir + " && cat agent/tree_order.go"},
		},
		{
			id: "call_shell_failed", tool: "shell",
			note: "A command that exited 1: still a result, not an error, with [exit 1] at its end.",
			args: map[string]any{"command": "test -f agent/missing.go"},
		},
		{
			id: "call_shell_windowed", tool: "shell",
			note:      "A long output, windowed: a digest of its head and tail, then [exit 0 · output windowed — read more with read_transcript(...)] (its job id fixed, its state left off).",
			args:      map[string]any{"command": "seq 1 3000"},
			normalize: withFixedJob,
		},
		{
			id: "call_shell_timeout", tool: "shell",
			note:             "A command still running when its foreground wait timed out (this call's wait is 2s): it keeps running as a job, and the footer says so in several parts (its job id and the wait's seconds fixed, its state left off). It sleeps far longer than the recording takes, so the job calls after it always find it running until call_job_stop stops it.",
			args:             map[string]any{"command": "printf 'started\\n'; " + idleShellCommand},
			foregroundWaitMS: 2000,
			normalize:        withFixedJob,
		},
		{
			id: "call_job_status", tool: "job_status",
			note:      "The job the timed-out command left running, checked: its id read from that call's result, then fixed.",
			argsFrom:  jobTarget(t, "call_shell_timeout"),
			normalize: withFixedJobClock,
		},
		{
			id: "call_job_list", tool: "job_list",
			note:      "The session's jobs, that one running (rows in a stable order).",
			args:      map[string]any{},
			normalize: withFixedJobList,
		},
		{
			id: "call_job_stop", tool: "job_stop",
			note:      "The same job stopped.",
			argsFrom:  jobTarget(t, "call_shell_timeout"),
			normalize: withFixedJobClock,
		},
		{
			id: "call_watch_timer", tool: "job_watch",
			note: "A one-shot timer the session set for itself, with a note.",
			args: map[string]any{"operation": "create", "source": "self", "after_seconds": 300, "note": "Check the deploy finished."},
		},
		{
			id: "call_watch_repeat", tool: "job_watch",
			note: "A repeating timer, with a note.",
			args: map[string]any{"operation": "create", "source": "self", "repeat_seconds": 600, "note": "Look over the open PRs."},
		},
		{
			id: "call_watch_list", tool: "job_watch",
			note:      "The session's watches, both timers (each created at the fixture's start).",
			args:      map[string]any{"operation": "list"},
			normalize: withFixedTimes,
		},
		{
			id: "call_watch_inspect", tool: "job_watch",
			note:      "The one-shot timer, inspected (created at the fixture's start).",
			argsFrom:  watchOperation(t, "inspect", "call_watch_timer"),
			normalize: withFixedTimes,
		},
		{
			id: "call_watch_clear", tool: "job_watch",
			note:     "The same timer, cleared.",
			argsFrom: watchOperation(t, "clear", "call_watch_timer"),
		},
		{
			id: "call_read_transcript", tool: "read_transcript",
			note: "An earlier session's transcript read as markdown (the default): its JSON envelope.",
			args: map[string]any{"transcript_ref": "local:" + toolWireEarlierSession},
		},
		{
			id: "call_read_transcript_outline", tool: "read_transcript",
			note: "The same transcript read as an outline, whose envelope is flat.",
			args: map[string]any{"transcript_ref": "local:" + toolWireEarlierSession, "format": "outline"},
		},
		{
			id: "call_find_sessions", tool: "find_session_transcripts",
			note: "A search of the project's sessions for a phrase the earlier one said.",
			args: map[string]any{"query": "settle race"},
		},
		{
			id: "call_find_sessions_catalog", tool: "find_session_transcripts",
			note:      "The project's recent sessions, with no query: the earlier session and the recording one (its id, update time and project fixed).",
			args:      map[string]any{},
			normalize: withFixedCurrentSession(s.ID()),
		},
		{
			id: "call_task_list_add", tool: "task_list",
			note:      "Three tasks added to an empty list. Its state is the whole list, each task's store-minted times fixed.",
			args:      map[string]any{"add": []map[string]any{{"type": "research", "description": "Reproduce the settle race", "prompt": "Run go test -race ./agent until the settle race shows."}, {"type": "fix", "description": "Order the drain before settle", "prompt": "Make the drain finish before settle reads the tree."}, {"type": "verify", "description": "Run the race detector again", "prompt": "Run go test -race ./agent -count=20."}}},
			normalize: withFixedTimes,
		},
		{
			id: "call_task_list_start", tool: "task_list",
			note:      "The first task started.",
			args:      map[string]any{"update": []map[string]any{{"id": 1, "status": "in_progress"}}},
			normalize: withFixedTimes,
		},
		{
			id: "call_task_list_done", tool: "task_list",
			note:      "The first task done with a note; the daemon starts the next one itself, so the state shows task 2 in progress though the call never named it.",
			args:      map[string]any{"update": []map[string]any{{"id": 1, "status": "done", "notes": "Reproduced in 3 of 20 runs."}}},
			normalize: withFixedTimes,
		},
		{
			id: "call_task_list_view", tool: "task_list",
			note:      "A bare call: the list, changing nothing.",
			args:      map[string]any{},
			normalize: withFixedTimes,
		},
		{
			id: "call_worktree_create", tool: "manage_worktree", inRepo: true, normalize: withFixedRepo(repo),
			note: "A worktree created from the repository's main branch; the session moves into it.",
			args: map[string]any{"operation": "create", "name": "settle-fix"},
		},
		{
			id: "call_worktree_list", tool: "manage_worktree", inRepo: true, normalize: withFixedRepo(repo),
			note: "The repository's managed worktrees, and the lane git made without evener under unmanaged.",
			args: map[string]any{"operation": "list"},
		},
		{
			id: "call_worktree_exit", tool: "manage_worktree", inRepo: true, normalize: withFixedRepo(repo),
			note: "The session leaves the worktree for the main checkout.",
			args: map[string]any{"operation": "exit"},
		},
		{
			id: "call_worktree_switch", tool: "manage_worktree", inRepo: true, normalize: withFixedRepo(repo),
			note: "The session moves back into the worktree.",
			args: map[string]any{"operation": "switch", "name": "settle-fix"},
		},
		{
			id: "call_worktree_switch_again", tool: "manage_worktree", inRepo: true, normalize: withFixedRepo(repo),
			note: "A switch to the worktree the session is already in, which changes nothing.",
			args: map[string]any{"operation": "switch", "name": "settle-fix"},
		},
		{
			id: "call_worktree_exit_again", tool: "manage_worktree", inRepo: true, normalize: withFixedRepo(repo),
			note: "The session leaves the worktree again, so it can be removed. The call and its result match the first exit's, so the registry appends its repetition nudge after the JSON.",
			args: map[string]any{"operation": "exit"},
		},
		{
			id: "call_worktree_remove", tool: "manage_worktree", inRepo: true, normalize: withFixedRepo(repo),
			note: "The worktree removed.",
			args: map[string]any{"operation": "remove", "name": "settle-fix"},
		},
		{
			id: "call_worktree_sweep", tool: "manage_worktree", inRepo: true, normalize: withFixedRepo(repo),
			note: "A sweep with nothing it may remove: the removed worktree is still in its grace period, and the lane has no evener record.",
			args: map[string]any{"operation": "sweep"},
		},
		{
			id: "call_worktree_adopt", tool: "manage_worktree", inRepo: true, normalize: withFixedRepo(repo),
			note: "A worktree git made under the managed root without evener, adopted as a managed one.",
			args: map[string]any{"operation": "adopt", "path": lane},
		},
		{
			id: "call_ask_user", tool: "ask_user",
			note: "A question put to the user, run for real: the tool posts it and answers with its fixed acknowledgement. toolWireAnswers, the user's reply, follows in the next turn.",
			args: map[string]any{"questions": []map[string]any{{
				"header":   "Deploy",
				"question": "Ship the settle fix tonight, or wait for the race run?",
				"options": []map[string]any{
					{"label": "Ship tonight", "description": "The fix is small and the drain test passes.", "recommended": true},
					{"label": "Wait", "description": "Let go test -race run overnight first."},
				},
			}}},
		},
		{
			id: "call_web_fetch", tool: "web_fetch",
			note:   "Hand-written (web_fetch needs the network and a model): a fetched page's JSON result, with size_bytes.",
			args:   map[string]any{"url": "https://example.com/release-notes", "question": "What changed in the settle pass?"},
			output: string(webFetch),
		},
		{
			id: "call_web_search", tool: "web_search",
			note:   "Hand-written (web_search needs the network and a model): one result per line.",
			args:   map[string]any{"query": "go race detector settle drain"},
			output: "Go race detector docs https://go.dev/doc/articles/race_detector\nData races in Go https://example.com/races\n",
		},
		{
			id: "call_use_skill", tool: "use_skill",
			note:      "A skill activation, the skill installed in the workspace. Its tool state (the session's random id, a digest of the rendered skill) changes every run, so it is left off.",
			args:      map[string]any{"skill_name": "systematic-debugging"},
			normalize: withoutState,
		},
		{
			id: "call_mcp", tool: "github__create_issue",
			note:   "Hand-written (needs an MCP server): an MCP tool, named <server>__<tool> the way agent/internal/mcp's manager namespaces it.",
			args:   map[string]any{"title": "Tree settle races the drain", "body": "Seen in go test -race."},
			output: `{"number":3210,"url":"https://github.com/prime-radiant-inc/evener/issues/3210"}`,
		},
		{
			id: "call_mcp_hyphenated", tool: "linear_app__list_issues",
			note:   "Hand-written (needs an MCP server): an MCP tool whose server name had a hyphen (linear-app), which the manager turns into an underscore.",
			args:   map[string]any{"team": "EVE"},
			output: `{"issues":[]}`,
		},
		{
			id: "call_unknown", tool: "reindex_workspace",
			note:   "Hand-written: a tool no step summary covers (no such tool exists); only its name matters.",
			args:   map[string]any{"scope": "agent"},
			output: "reindexed 42 files",
		},
		{
			id: "call_notes_agent_set", tool: "notes_agent_set",
			note: "The agent's own note cleared with an empty note. The output is the tool's plain acknowledgement; the step's words read the empty note as a clear.",
			args: map[string]any{"content": ""},
		},
		{
			id: "call_notes_read", tool: "notes_read",
			note: "The session notes read with nothing recorded: the tool says there are none.",
			args: map[string]any{},
		},
		{
			id: "call_urls_add", tool: "urls_add",
			note:      "A labelled link added. The tool names the entry's minted id in its output (where urls_remove reads it) and carries the entry's added_at in its state; the id is fixed in the items and added_at here.",
			args:      map[string]any{"url": "https://example.com/ci/42", "label": "CI run"},
			normalize: withFixedURLClock,
		},
		{
			id: "call_urls_remove", tool: "urls_remove",
			note: "The link the call before it added, removed by the id that call's result named (the minted id fixed in the items).",
			argsFrom: func(earlier map[string]tool.ExecResult) map[string]any {
				match := toolWireURLID.FindStringSubmatch(earlier["call_urls_add"].Output)
				if len(match) < 2 {
					t.Fatalf("urls_add's result names no entry id: %q", earlier["call_urls_add"].Output)
				}
				recordedURLID = match[1]
				return map[string]any{"id": match[1]}
			},
		},
		{
			id: "call_update_goal", tool: "update_goal",
			note: "A goal marked complete when the session registered none: the tool recorded nothing and says so, which the step's words report as no goal set.",
			args: map[string]any{"status": "complete"},
		},
		{
			id: "call_compact_context", tool: "compact_context",
			note: "An empty note with no instructions and no reload_skills: the tool clears the note without asking for a compaction, and the first sentence of its output is what the step's words read.",
			args: map[string]any{"note_to_self": ""},
		},
		{
			id: "call_model_list", tool: "model_list",
			note: "The first page of the model list, bounded to one choice so a continuation follows (its cursor fixed in the items).",
			args: map[string]any{"max_count": 1},
		},
		{
			id: "call_model_list_next", tool: "model_list",
			note: "The next page, by the cursor the first page's result named: the step's words read the cursor as a further listing (its cursor fixed in the items).",
			argsFrom: func(earlier map[string]tool.ExecResult) map[string]any {
				var page struct {
					Next string `json:"next"`
				}
				if err := json.Unmarshal([]byte(earlier["call_model_list"].Output), &page); err != nil {
					t.Fatalf("model_list first page: %v", err)
				}
				if page.Next == "" {
					t.Fatalf("model_list first page names no cursor: %q", earlier["call_model_list"].Output)
				}
				recordedModelCursor = page.Next
				return map[string]any{"cursor": page.Next, "max_count": 1}
			},
		},
		{
			id: "call_doctor_evener", tool: "doctor_evener",
			note: "An earlier session's transcript rendered from the session's own state root: the command and selector are what the step's words name.",
			args: map[string]any{"command": "transcript", "selector": toolWireEarlierSession},
		},
		{
			id: "call_communicate", tool: "communicate",
			note: "A final report to the parent: next=\"send_and_end_turn\" (default) ends the turn, and the step's words read it as done. The output envelope is optional unless a schema requires it.",
			args: map[string]any{
				"content": "The settle race is fixed.",
				"next":    "send_and_end_turn",
				"output":  map[string]any{"message": "", "data": map[string]any{}, "artifacts": []any{}},
			},
		},
	}

	announce := llm.Message{Role: llm.RoleAssistant}
	results := llm.Message{Role: llm.RoleTool}
	notes := make(map[string]string, len(calls))
	earlier := make(map[string]tool.ExecResult, len(calls))
	for _, call := range calls {
		args, err := json.Marshal(call.arguments(earlier))
		if err != nil {
			t.Fatalf("%s arguments: %v", call.id, err)
		}
		output, isErr := call.output, false
		var state json.RawMessage
		if output == "" {
			session, env := s, s.env
			if call.inRepo {
				// A worktree call moves the session's environment, so each reads
				// the one the call before it left.
				session, env = repo.s, repo.s.currentEnv()
			}
			res := call.execute(session, env, args)
			earlier[call.id] = res
			// The result as a session records it, less its duration, which
			// differs every run.
			if call.normalize != nil {
				res = call.normalize(res)
			}
			output, isErr, state = res.Output, res.IsError, res.ToolState
			if isErr {
				t.Fatalf("%s: the %s call failed: %s", call.id, call.tool, output)
			}
		}
		announce.Content = append(announce.Content, llm.ContentPart{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: call.id, Name: call.tool, Arguments: args},
		})
		results.Content = append(results.Content, llm.ContentPart{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: call.id, Name: call.tool, Content: output, IsError: isErr, ToolState: state},
		})
		notes[call.id] = call.note
	}
	reg := apptranscript.NewToolCallRegistry()
	items, _ := apptranscript.ProjectTurnParts("turn_1", 1, schema.Turn{Kind: schema.TurnAssistant, Message: announce, Timestamp: wireFixtureStart}, reg, nil, nil)
	resultItems, _ := apptranscript.ProjectTurnParts("turn_1", 2, schema.Turn{Kind: schema.TurnToolResults, Message: results, Timestamp: wireFixtureStart.Add(2 * time.Second)}, reg, nil, nil)
	items = append(items, resultItems...)
	// The user's reply to the ask_user question starts the next turn.
	userItems, _ := apptranscript.ProjectTurnParts("turn_2", 3, schema.Turn{Kind: schema.TurnUserInput, Message: llm.User(toolWireAnswers), Timestamp: wireFixtureStart.Add(60 * time.Second)}, reg, nil, nil)
	items = append(items, userItems...)

	checkWireFixture(t, toolWireFixturePath, struct {
		Note  string               `json:"note"`
		Cwd   string               `json:"cwd"`
		Notes map[string]string    `json:"notes"`
		Items []appwire.ThreadItem `json:"items"`
	}{
		Note:  "One ASSISTANT entry announcing one call per tool, the TOOL_RESULTS entry answering them, and the user's reply to the ask_user question, projected through apptranscript. Each core tool ran for real against a temp workspace, recorded as cwd; notes marks the few outputs hand-written because their tool can't run in a test.",
		Cwd:   toolWireCwd,
		Notes: notes,
		Items: toolWireRelocated(t, items, func(text string) string {
			// A job's id and a watch's are random, in a call's arguments as in
			// its result. This runs once over every item, so each keeps its
			// number from call to call.
			text = toolWireIDsNumbered(strings.ReplaceAll(text, dir, toolWireCwd), toolWireJobID, "job")
			text = toolWireIDsNumbered(text, toolWireWatchID, "watch")
			// The URL entry's id and the model list's cursor differ every run;
			// each is fixed here, in the arguments that name it as in the
			// results that printed it.
			if recordedURLID != "" {
				text = strings.ReplaceAll(text, recordedURLID, "url_fixture_1")
			}
			if recordedModelCursor != "" {
				text = strings.ReplaceAll(text, recordedModelCursor, "cursor_fixture_1")
			}
			return toolWireRepoRelocated(repo, text)
		}),
	}, "the AppWire package, frontend and iPhone tests that read it")
}

// toolWireRelocated rewrites every machine-specific spelling, wherever it
// appears in the items (a shell command's cd, glob's paths, a skill's source,
// an adopted worktree's path), through relocate.
func toolWireRelocated(t *testing.T, items []appwire.ThreadItem, relocate func(string) string) []appwire.ThreadItem {
	t.Helper()
	encoded, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("encode items: %v", err)
	}
	var relocated []appwire.ThreadItem
	if err := json.Unmarshal([]byte(relocate(string(encoded))), &relocated); err != nil {
		t.Fatalf("decode items: %v", err)
	}
	return relocated
}

// A call's arguments are its own, or built from the results of the calls
// before it when it has argsFrom.
func TestToolWireCallArgumentsFromEarlierResults(t *testing.T) {
	t.Parallel()
	static := toolWireCall{args: map[string]any{"path": "agent"}}
	if got := static.arguments(nil); got["path"] != "agent" {
		t.Fatalf("static arguments = %v, want its own args", got)
	}
	built := toolWireCall{
		args: map[string]any{"ignored": true},
		argsFrom: func(earlier map[string]tool.ExecResult) map[string]any {
			return map[string]any{"job_id": earlier["call_a"].Output}
		},
	}
	got := built.arguments(map[string]tool.ExecResult{"call_a": {Output: "job_123"}})
	if len(got) != 1 || got["job_id"] != "job_123" {
		t.Fatalf("built arguments = %v, want the earlier result's output as target", got)
	}
}

// A recorded shell command slower than call_shell_timeout's foreground wait
// still finishes in the foreground: that wait belongs to that call alone. A
// command that ran past it under load became a job, and its result carried the
// job's raw 1 KiB tail in place of the digest (#3357).
func TestToolWireShellCallsFinishPastTheTimeoutCallsWait(t *testing.T) {
	t.Parallel()
	_, s := toolWireWorkspace(t)
	args, err := json.Marshal(map[string]any{"command": "ls >/dev/null; sleep 3; echo settled"})
	if err != nil {
		t.Fatal(err)
	}
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "call_slow", Name: "shell", Arguments: args})
	if !strings.HasPrefix(res.Output, "settled\n[exit 0]") {
		t.Fatalf("a 3s command became a job, or failed: %q", res.Output)
	}
}

// A tool call's output reaches a consumer twice: once as TOOL_CALL_OUTPUT_DELTA
// events and once on the TOOL_CALL_END that settles it. The end event's copy is
// the one that can be bounded without losing anything a live consumer does not
// already hold -- the deltas carry every byte, so the end event carries only the
// excerpt a reader that missed them renders.
//
// Measuring both per call makes the duplication visible as a ratio, so the
// benchmark states what the change removes rather than requiring a second run
// against another revision.
func BenchmarkToolCallOutputWireBytes(b *testing.B) {
	for _, size := range toolWireSizes {
		b.Run(size.name, func(b *testing.B) {
			text := toolWireText(size.bytes)
			b.ReportAllocs()
			b.ResetTimer()
			var deltaBytes, endBytes int
			for i := 0; i < b.N; i++ {
				deltaBytes, endBytes = toolCallWireBytes(text)
			}
			b.StopTimer()
			b.ReportMetric(float64(deltaBytes), "delta-bytes/call")
			b.ReportMetric(float64(endBytes), "end-bytes/call")
			if deltaBytes > 0 {
				b.ReportMetric(100*float64(endBytes)/float64(deltaBytes), "%of-deltas")
			}
		})
	}
}

// BenchmarkToolCallEndWireBytes measures the end event alone, so the bound's
// effect reads on its own line rather than as a difference of two totals.
func BenchmarkToolCallEndWireBytes(b *testing.B) {
	for _, size := range toolWireSizes {
		b.Run(size.name, func(b *testing.B) {
			text := toolWireText(size.bytes)
			b.ReportAllocs()
			b.ResetTimer()
			var endBytes int
			for i := 0; i < b.N; i++ {
				endBytes = toolCallEndWireBytes(text)
			}
			b.StopTimer()
			b.ReportMetric(float64(endBytes), "end-bytes/call")
		})
	}
}

var toolWireSizes = []struct {
	name  string
	bytes int
}{
	{name: "1KB", bytes: 1 << 10},
	{name: "20KB", bytes: 20 << 10},
	{name: "50KB", bytes: 50 << 10},
	{name: "256KB", bytes: 256 << 10},
}

func toolWireText(n int) string {
	full := make([]byte, n)
	for i := range full {
		full[i] = 'x'
	}
	return string(full)
}

// toolCallEndWireBytes is the encoded size of the event that settles a call
// whose full output was text.
func toolCallEndWireBytes(text string) int {
	excerpt, fullBytes := events.BoundToolField(text)
	encoded, err := json.Marshal(events.ToolCallEndData{
		ToolName: "read_file", CallID: "call_abc", ArgumentsJSON: `{"path":"/tmp/x"}`,
		Output: excerpt, OutputBytes: fullBytes,
	})
	if err != nil {
		panic(err)
	}
	return len(encoded)
}

// toolCallWireBytes is one call's emitted JSON: the delta events the emitter
// splits text into, and the end event that settles it.
func toolCallWireBytes(text string) (deltaBytes, endBytes int) {
	const chunk = 4000
	for i := 0; i < len(text); i += chunk {
		j := min(i+chunk, len(text))
		encoded, err := json.Marshal(events.ToolCallOutputDeltaData{ToolName: "read_file", CallID: "call_abc", Delta: text[i:j]})
		if err != nil {
			panic(err)
		}
		deltaBytes += len(encoded)
	}
	return deltaBytes, toolCallEndWireBytes(text)
}

// BenchmarkToolCallEndUnboundedWireBytes is the contrast the bound is measured
// against: the same event carrying the whole output, encoded for every size, so
// the bounded figure above can be compared without checking out another
// revision. It is a benchmark rather than an assertion because it states a cost,
// not a contract.
func BenchmarkToolCallEndUnboundedWireBytes(b *testing.B) {
	for _, size := range toolWireSizes {
		b.Run(size.name, func(b *testing.B) {
			text := toolWireText(size.bytes)
			b.ReportAllocs()
			b.ResetTimer()
			var endBytes int
			for i := 0; i < b.N; i++ {
				encoded, err := json.Marshal(events.ToolCallEndData{
					ToolName: "read_file", CallID: "call_abc", ArgumentsJSON: `{"path":"/tmp/x"}`,
					Output: text,
				})
				if err != nil {
					b.Fatal(err)
				}
				endBytes = len(encoded)
			}
			b.StopTimer()
			b.ReportMetric(float64(endBytes), "end-bytes/call")
			b.ReportMetric(float64(len(text)), "output-bytes")
			b.ReportMetric(float64(endBytes)/float64(len(text)), "wire-per-output-byte")
		})
	}
}

func TestSession_OpenAIResponsesMalformedToolCallRecoveryUsesSafeReplay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const malformedArgs = `{"value": broken`
	const correctedArgs = `{"value":"\u0066ixed"}`
	const firstReasoning = "\tα\n\nβ\r\n"
	reasoningText := func(text string) map[string]any { return map[string]any{"type": "reasoning_text", "text": text} }
	summaryText := func(text string) map[string]any { return map[string]any{"type": "summary_text", "text": text} }

	var mu sync.Mutex
	var requestBodies [][]byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}

		mu.Lock()
		requestBodies = append(requestBodies, append([]byte(nil), body...))
		requestIndex := len(requestBodies)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		switch requestIndex {
		case 1:
			writeResponsesFunctionCall(t, w, flusher, "resp_bad", "call_bad", "my_strict_tool", malformedArgs)
		case 2:
			writeResponsesTerminal(t, w, flusher, "resp_fixed", []any{
				map[string]any{
					"type": "reasoning", "id": "rs_mixed", "encrypted_content": "opaque",
					"content": []any{reasoningText(firstReasoning), summaryText("s_1 "), reasoningText(""), reasoningText(" \t")},
					"summary": []any{summaryText(" s_2 "), summaryText("")},
				},
				map[string]any{"type": "reasoning", "id": "rs_untyped", "content": []any{map[string]any{"text": " r_0\n\n "}}},
				map[string]any{"type": "reasoning", "id": "rs_plain", "content": []any{reasoningText(firstReasoning)}},
				map[string]any{"type": "reasoning", "id": "rs_blank", "content": []any{reasoningText(" \t"), reasoningText("")}},
				map[string]any{"type": "reasoning", "id": "rs_summary", "summary": []any{summaryText("")}},
				map[string]any{"type": "function_call", "id": "fc_fixed", "call_id": "call_fixed"},
				map[string]any{"type": "function_call", "id": "fc_repeat", "call_id": "call_fixed", "name": "my_strict_tool", "arguments": correctedArgs},
			})
		case 3:
			args := mustJSON(t, map[string]any{
				"content": "recovered",
				"next":    "send_and_end_turn",
				"output": map[string]any{
					"message":   "",
					"data":      map[string]any{},
					"artifacts": []string{},
				},
			})
			writeResponsesFunctionCall(t, w, flusher, "resp_done", "call_done", "communicate", args)
		case 4:
			args := mustJSON(t, map[string]any{
				"content": "restored",
				"next":    "send_and_end_turn",
				"output": map[string]any{
					"message":   "",
					"data":      map[string]any{},
					"artifacts": []string{},
				},
			})
			writeResponsesFunctionCall(t, w, flusher, "resp_restored", "call_restored", "communicate", args)
		default:
			t.Errorf("unexpected request %d body: %s", requestIndex, string(body))
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	client := registryClientAt(t, dir, map[string]registry.Provider{"openai": openaiInstance(srv.URL)}, []string{"openai"})
	profile := resolveClientProfile(t, client, "openai/gpt-5.4")

	sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	var toolInputs []any
	sess.registerTool("my_strict_tool", "requires valid JSON arguments", map[string]any{
		"type": "object",
		"properties": map[string]any{
			"value": map[string]any{"type": "string"},
		},
		"required": []string{"value"},
	}, func(_ context.Context, input any) (any, error) {
		toolInputs = append(toolInputs, input)
		return "corrected call ran", nil
	})

	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := sess.ProcessInput(ctx, "trigger malformed tool call", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(got, "recovered") {
		t.Fatalf("ProcessInput output = %q, want recovered", got)
	}
	if len(toolInputs) != 1 {
		t.Fatalf("strict tool executions = %d, want only the corrected call", len(toolInputs))
	}
	toolInput, ok := toolInputs[0].(map[string]any)
	if !ok || toolInput["value"] != "fixed" {
		t.Fatalf("strict tool input = %#v, want corrected value", toolInputs[0])
	}

	meta := sess.Meta()
	transcriptPath := sess.TranscriptPath()
	sess.Close()
	<-eventsDone

	storedCall, ok := findToolCallInHistory(sess.history, "call_bad")
	if !ok {
		t.Fatalf("missing assistant tool call in session history: %s", turnKinds(sess.history))
	}
	if got := string(storedCall.Arguments); got != "{}" {
		t.Fatalf("stored tool-call arguments = %q, want {}", got)
	}
	if got := storedCall.RawArguments; got != malformedArgs {
		t.Fatalf("stored tool-call raw arguments = %q, want the malformed bytes verbatim %q", got, malformedArgs)
	}

	result, ok := findToolResultInHistory(sess.history, "call_bad")
	if !ok {
		t.Fatalf("missing error tool result for call_bad: %s", turnKinds(sess.history))
	}
	if !result.IsError || !result.PrevalOnly {
		t.Fatalf("tool result = %+v, want pre-validation error", result)
	}
	if !strings.Contains(fmt.Sprint(result.Content), "arguments were not valid JSON") {
		t.Fatalf("tool result content = %q, want invalid-JSON diagnostic", fmt.Sprint(result.Content))
	}
	// The coaching must quote the region of the model's own arguments that
	// failed parsing; `{"value": broken` fails at a byte offset, so the
	// excerpt marks it with >>>.
	if got := fmt.Sprint(result.Content); !strings.Contains(got, "near byte") || !strings.Contains(got, ">>>") {
		t.Fatalf("tool result content = %q, want failing-input excerpt", got)
	}

	_, entries, skipped, err := transcriptview.ReadTranscript(context.Background(), transcriptPath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscript: %v", err)
	}
	if skipped != 0 {
		t.Fatalf("transcriptview.ReadTranscript skipped %d records, want 0", skipped)
	}
	durableHistory := ResumeHistory(entries)
	type thinkingRecord struct {
		Text             string
		Content, Summary []llm.ResponsesReasoningPart
	}
	wantThinking := map[string]thinkingRecord{
		"rs_mixed": {
			Text: firstReasoning + "\n\ns_1 ",
			Content: []llm.ResponsesReasoningPart{
				{Type: "reasoning_text", Text: firstReasoning},
				{Type: "summary_text", Text: "s_1 "},
				{Type: "reasoning_text", Text: ""},
				{Type: "reasoning_text", Text: " \t"},
			},
			Summary: []llm.ResponsesReasoningPart{{Type: "summary_text", Text: " s_2 "}, {Type: "summary_text", Text: ""}},
		},
		"rs_untyped": {Text: " r_0\n\n "},
		"rs_plain":   {Text: firstReasoning, Content: []llm.ResponsesReasoningPart{{Type: "reasoning_text", Text: firstReasoning}}},
		"rs_blank":   {Content: []llm.ResponsesReasoningPart{{Type: "reasoning_text", Text: " \t"}, {Type: "reasoning_text", Text: ""}}},
		"rs_summary": {Summary: []llm.ResponsesReasoningPart{{Type: "summary_text", Text: ""}}},
	}
	checkThinking := func(stage string, history []schema.Turn) {
		t.Helper()
		got := map[string]thinkingRecord{}
		for _, turn := range history {
			for _, part := range turn.Message.Content {
				if thinking := part.Thinking; thinking != nil {
					got[thinking.ID] = thinkingRecord{thinking.Text, thinking.ResponsesContentParts, thinking.ResponsesSummaryParts}
				}
			}
		}
		if !reflect.DeepEqual(got, wantThinking) {
			t.Errorf("%s reasoning = %#v, want %#v", stage, got, wantThinking)
		}
	}
	checkThinking("live history", sess.history)
	checkThinking("reopened transcript", durableHistory)
	durableCall, ok := findToolCallInHistory(durableHistory, "call_bad")
	if !ok || string(durableCall.Arguments) != "{}" {
		t.Fatalf("durable call_bad = %+v, want arguments {}", durableCall)
	}
	if ok && durableCall.RawArguments != malformedArgs {
		t.Fatalf("durable call_bad raw arguments = %q, want the malformed bytes verbatim %q", durableCall.RawArguments, malformedArgs)
	}
	// The durable record must preserve the model's raw argument bytes
	// verbatim — the post-mortem can see what was actually sent, not just
	// the empty object the replay-safe form carries.
	transcriptLines := readTranscriptLines(t, transcriptPath)
	requireTranscriptRawArguments(t, transcriptLines, malformedArgs)
	durableResult, ok := findToolResultInHistory(durableHistory, "call_bad")
	if !ok || !durableResult.IsError || !durableResult.PrevalOnly {
		t.Fatalf("durable call_bad result = %+v, want pre-validation error", durableResult)
	}
	callIndex := turnIndexWithToolCall(durableHistory, "call_bad")
	resultIndex := turnIndexWithToolResult(durableHistory, "call_bad")
	if callIndex < 0 || resultIndex <= callIndex {
		t.Fatalf("durable call/result order = call:%d result:%d, want call before result", callIndex, resultIndex)
	}
	// The doctor transcript render must show the raw text for such a call.
	requireDoctorShowsRawArguments(t, dir, meta.ID, malformedArgs)

	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		profile,
		execenv.NewLocalExecutionEnvironment(dir),
		meta,
		RestoreSessionConfig{
			StateDir: dir,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	checkThinking("cold restore", restored.history)
	restoredEventsDone := make(chan struct{})
	go func() {
		defer close(restoredEventsDone)
		for range restored.Events() {
		}
	}()
	defer func() {
		restored.Close()
		<-restoredEventsDone
	}()

	restoreCtx, cancelRestore := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelRestore()
	restoredOutput, err := restored.ProcessInput(restoreCtx, "continue after restore", nil)
	if err != nil {
		t.Fatalf("restored ProcessInput: %v", err)
	}
	if !strings.Contains(restoredOutput, "restored") {
		t.Fatalf("restored ProcessInput output = %q, want restored", restoredOutput)
	}

	mu.Lock()
	bodies := append([][]byte(nil), requestBodies...)
	mu.Unlock()
	if len(bodies) != 4 {
		t.Fatalf("OpenAI Responses request count = %d, want 4", len(bodies))
	}
	// raw_arguments is a transcript diagnostic; it must never reach a provider.
	for i, body := range bodies {
		if strings.Contains(string(body), "raw_arguments") {
			t.Fatalf("request %d serialized raw_arguments to the provider: %s", i+1, body)
		}
	}

	second := decodeResponsesRequest(t, bodies[1])
	if _, ok := second["previous_response_id"]; ok {
		t.Fatalf("minimal recovery slice must use full-history replay, got previous_response_id in %s", string(bodies[1]))
	}

	input := responsesInputItems(t, second)
	replayedCall := findResponsesItem(t, input, "function_call", "call_id", "call_bad")
	if replayedCall == nil {
		t.Fatalf("second request missing replayed function_call for call_bad: %#v", input)
	}
	if gotArgs, _ := replayedCall["arguments"].(string); gotArgs != "{}" {
		t.Fatalf("replayed malformed function_call arguments = %q, want {}", gotArgs)
	}

	errorOutput := findResponsesItem(t, input, "function_call_output", "call_id", "call_bad")
	if errorOutput == nil {
		t.Fatalf("second request missing function_call_output for call_bad: %#v", input)
	}
	if _, exists := errorOutput["is_error"]; exists {
		t.Fatalf("function_call_output carried rejected top-level is_error field: %#v", errorOutput)
	}
	output, ok := errorOutput["output"].(string)
	if !ok {
		t.Fatalf("function_call_output.output = %#v, want string", errorOutput["output"])
	}
	if !strings.Contains(output, `"is_error":true`) || !strings.Contains(output, "arguments were not valid JSON") {
		t.Fatalf("function_call_output.output = %q, want wrapped error content", output)
	}
	if !strings.Contains(output, "near byte") {
		t.Fatalf("function_call_output.output = %q, want failing-input excerpt", output)
	}

	var firstReplay []json.RawMessage
	const wantReasoning = `{"encrypted_content":"opaque","id":"rs_mixed","summary":[{"text":" s_2 ","type":"summary_text"},{"text":"","type":"summary_text"}],"type":"reasoning"}`
	for _, requestIndex := range []int{2, 3} {
		var request struct {
			Input []json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(bodies[requestIndex], &request); err != nil {
			t.Fatal(err)
		}
		if requestIndex == 2 {
			firstReplay = request.Input
		} else {
			if len(request.Input) <= len(firstReplay) {
				t.Fatalf("cold replay input has %d items after %d on first replay", len(request.Input), len(firstReplay))
			}
			for i, want := range firstReplay {
				if got := request.Input[i]; !bytes.Equal(want, got) {
					t.Fatalf("cold replay input[%d] = %s, first replay = %s", i, got, want)
				}
			}
		}
		var calls int
		var reasoningIDs []string
		for _, rawItem := range request.Input {
			var item struct {
				ID        string `json:"id"`
				Type      string `json:"type"`
				CallID    string `json:"call_id"`
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			}
			if err := json.Unmarshal(rawItem, &item); err != nil {
				t.Fatal(err)
			}
			if item.Type == "reasoning" {
				reasoningIDs = append(reasoningIDs, item.ID)
				if bytes.Contains(rawItem, []byte(`"id":"rs_mixed"`)) && string(rawItem) != wantReasoning {
					t.Fatalf("request %d reasoning = %s, want %s", requestIndex+1, rawItem, wantReasoning)
				}
			}
			if item.Type != "function_call" || item.CallID != "call_fixed" {
				continue
			}
			calls++
			if item.Name != "my_strict_tool" || item.Arguments != correctedArgs {
				t.Fatalf("request %d replayed call = %s", requestIndex+1, rawItem)
			}
		}
		if calls != 1 {
			t.Fatalf("request %d replayed the corrected call %d times, want once", requestIndex+1, calls)
		}
		if want := []string{"rs_mixed", "rs_plain", "rs_blank", "rs_summary"}; !slices.Equal(reasoningIDs, want) {
			t.Errorf("request %d replayed reasoning IDs = %q, want exactly %q", requestIndex+1, reasoningIDs, want)
		}
	}
}

// TestSession_OpenAIUnquotedKeyToolCallRecoversAndExecutes drives the real
// OpenAI Responses wire with a tool call whose arguments hold a bare
// identifier object key — the observed session-034TMrIEL8VtHauQnvpW0I failure
// ("invalid character 'i' looking for beginning of object key string"). The
// unquoted-key repair must quote the key, execute the call with the recovered
// arguments, and keep the model's raw bytes in the durable record.
func TestSession_OpenAIUnquotedKeyToolCallRecoversAndExecutes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const unquotedArgs = `{value: "recovered"}`

	var mu sync.Mutex
	var requestBodies [][]byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		requestBodies = append(requestBodies, append([]byte(nil), body...))
		requestIndex := len(requestBodies)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		switch requestIndex {
		case 1:
			writeResponsesFunctionCall(t, w, flusher, "resp_unq", "call_unq", "my_strict_tool", unquotedArgs)
		case 2:
			args := mustJSON(t, map[string]any{
				"content": "done after recovery",
				"next":    "send_and_end_turn",
				"output": map[string]any{
					"message":   "",
					"data":      map[string]any{},
					"artifacts": []string{},
				},
			})
			writeResponsesFunctionCall(t, w, flusher, "resp_done", "call_done", "communicate", args)
		default:
			t.Errorf("unexpected request %d body: %s", requestIndex, string(body))
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)

	client := registryClientAt(t, dir, map[string]registry.Provider{"openai": openaiInstance(srv.URL)}, []string{"openai"})
	profile := resolveClientProfile(t, client, "openai/gpt-5.4")

	sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	var toolInputs []any
	sess.registerTool("my_strict_tool", "requires valid JSON arguments", map[string]any{
		"type": "object",
		"properties": map[string]any{
			"value": map[string]any{"type": "string"},
		},
		"required": []string{"value"},
	}, func(_ context.Context, input any) (any, error) {
		toolInputs = append(toolInputs, input)
		return "recovered call ran", nil
	})

	repairedCh := drainRepairedEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := sess.ProcessInput(ctx, "trigger unquoted-key tool call", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(got, "done after recovery") {
		t.Fatalf("ProcessInput output = %q, want the recovered round's final message", got)
	}

	// The recovered call must have executed with the repaired arguments —
	// no wasted round trip, no JSON-parse error shown to the model.
	if len(toolInputs) != 1 {
		t.Fatalf("strict tool executions = %d, want the recovered call to execute", len(toolInputs))
	}
	toolInput, ok := toolInputs[0].(map[string]any)
	if !ok || toolInput["value"] != "recovered" {
		t.Fatalf("strict tool input = %#v, want recovered value", toolInputs[0])
	}
	result, ok := findToolResultInHistory(sess.history, "call_unq")
	if !ok {
		t.Fatalf("missing tool result for call_unq: %s", turnKinds(sess.history))
	}
	if result.IsError || result.PrevalOnly {
		t.Fatalf("tool result = %+v, want a successful execution result", result)
	}
	storedCall, ok := findToolCallInHistory(sess.history, "call_unq")
	if !ok {
		t.Fatalf("missing assistant tool call in session history: %s", turnKinds(sess.history))
	}
	// The record keeps both truths: the replay-safe {} arguments and the raw
	// unquoted bytes the model actually sent.
	if got := string(storedCall.Arguments); got != "{}" {
		t.Fatalf("stored tool-call arguments = %q, want the replay-safe {}", got)
	}
	if got := storedCall.RawArguments; got != unquotedArgs {
		t.Fatalf("stored tool-call raw arguments = %q, want the unquoted bytes verbatim %q", got, unquotedArgs)
	}

	sess.Close()
	repaired := <-repairedCh
	if len(repaired) != 1 || repaired[0].ToolName != "my_strict_tool" {
		t.Fatalf("EventToolCallRepaired = %+v, want one my_strict_tool repair", repaired)
	}
	joined := strings.Join(repaired[0].Changes, ";")
	if !strings.Contains(joined, "quote_object_key") {
		t.Fatalf("repair changes = %q, want the unquoted-key repair recorded", joined)
	}

	meta := sess.Meta()
	transcriptPath := sess.TranscriptPath()
	lines := readTranscriptLines(t, transcriptPath)
	requireTranscriptRawArguments(t, lines, unquotedArgs)

	// The doctor transcript render must show the raw text for such a call.
	requireDoctorShowsRawArguments(t, dir, meta.ID, unquotedArgs)

	mu.Lock()
	bodies := append([][]byte(nil), requestBodies...)
	mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("OpenAI Responses request count = %d, want 2", len(bodies))
	}
	// raw_arguments is a transcript diagnostic; it must never reach a provider.
	for i, body := range bodies {
		if strings.Contains(string(body), "raw_arguments") {
			t.Fatalf("request %d serialized raw_arguments to the provider: %s", i+1, body)
		}
	}
	second := decodeResponsesRequest(t, bodies[1])
	input := responsesInputItems(t, second)
	replayedCall := findResponsesItem(t, input, "function_call", "call_id", "call_unq")
	if replayedCall == nil {
		t.Fatalf("second request missing replayed function_call for call_unq: %#v", input)
	}
	// The recorded assistant message keeps the replay-safe {} form: the
	// repaired bytes executed, and the raw text lives in raw_arguments.
	if gotArgs, _ := replayedCall["arguments"].(string); gotArgs != "{}" {
		t.Fatalf("replayed recovered function_call arguments = %q, want the replay-safe {}", gotArgs)
	}
}

func writeResponsesFunctionCall(t *testing.T, w io.Writer, flusher http.Flusher, responseID, callID, name, args string) {
	t.Helper()

	item := map[string]any{
		"id":        "item_" + callID,
		"type":      "function_call",
		"status":    "completed",
		"call_id":   callID,
		"name":      name,
		"arguments": args,
	}
	writeSSE(t, w, flusher, "response.output_item.done", map[string]any{
		"type": "response.output_item.done",
		"item": item,
	})
	writeResponsesTerminal(t, w, flusher, responseID, []any{item})
}

func writeResponsesTerminal(t *testing.T, w io.Writer, flusher http.Flusher, responseID string, output []any) {
	t.Helper()
	writeSSE(t, w, flusher, "response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":     responseID,
			"model":  "gpt-5.2",
			"status": "completed",
			"output": output,
			"usage": map[string]any{
				"input_tokens":  1,
				"output_tokens": 1,
				"total_tokens":  2,
			},
		},
	})
}

func writeSSE(t *testing.T, w io.Writer, flusher http.Flusher, event string, payload any) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal SSE payload: %v", err)
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, body); err != nil {
		t.Fatalf("write SSE payload: %v", err)
	}
	if flusher != nil {
		flusher.Flush()
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return string(body)
}

// requireTranscriptRawArguments asserts the durable transcript preserves the
// model's raw argument bytes verbatim in the raw_arguments field — the
// post-mortem record of what was actually sent.
func requireTranscriptRawArguments(t *testing.T, lines []string, rawArgs string) {
	t.Helper()
	if !strings.Contains(strings.Join(lines, "\n"), `"raw_arguments":`+mustJSON(t, rawArgs)) {
		t.Fatalf("durable transcript does not preserve the raw arguments %q verbatim:\n%s", rawArgs, strings.Join(lines, "\n"))
	}
}

// requireDoctorShowsRawArguments asserts the doctor transcript render shows
// the raw argument text for a call whose arguments were not valid JSON.
func requireDoctorShowsRawArguments(t *testing.T, stateBase, sessionID, rawArgs string) {
	t.Helper()
	doc, err := doctor.Transcript(t.Context(), stateBase, sessionID, doctor.TranscriptOpts{})
	if err != nil {
		t.Fatalf("doctor.Transcript: %v", err)
	}
	if rendered := doctor.RenderTranscript(doc, "markdown"); !strings.Contains(rendered, rawArgs) {
		t.Fatalf("doctor transcript render hides the raw arguments:\n%s", rendered)
	}
}

func decodeResponsesRequest(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode Responses request: %v\n%s", err, string(body))
	}
	return req
}

func responsesInputItems(t *testing.T, req map[string]any) []any {
	t.Helper()
	input, ok := req["input"].([]any)
	if !ok {
		t.Fatalf("Responses request input = %#v, want []any", req["input"])
	}
	return input
}

func findResponsesItem(t *testing.T, items []any, itemType, key, value string) map[string]any {
	t.Helper()
	for _, itemAny := range items {
		item, ok := itemAny.(map[string]any)
		if !ok {
			continue
		}
		if item["type"] == itemType && item[key] == value {
			return item
		}
	}
	return nil
}

func findToolCallInHistory(history []schema.Turn, callID string) (*llm.ToolCallData, bool) {
	for i := range history {
		for j := range history[i].Message.Content {
			part := history[i].Message.Content[j]
			if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.ID == callID {
				return part.ToolCall, true
			}
		}
	}
	return nil, false
}

func turnIndexWithToolCall(history []schema.Turn, callID string) int {
	for i, turn := range history {
		for _, part := range turn.Message.Content {
			if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.ID == callID {
				return i
			}
		}
	}
	return -1
}

func webFetchRawPath(t *testing.T, cacheHome, rawURL, name string, started time.Time) string {
	t.Helper()
	root := filepath.Join(cacheHome, "evener", "web_cache")
	paths, err := filepath.Glob(filepath.Join(root, "*", "*", name))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 {
		t.Fatalf("raw cache paths = %v, want one successful-response cache", paths)
	}
	// A fetch can cross midnight UTC.
	key := shorthash.Sum([]byte(rawURL))
	for _, stamp := range []time.Time{started, time.Now()} {
		if paths[0] == filepath.Join(root, stamp.UTC().Format(time.DateOnly), key, name) {
			return paths[0]
		}
	}
	t.Fatalf("raw cache path %q outside the fetch date and URL bucket %q", paths[0], key)
	return ""
}

func TestWebFetchTool_Integration(t *testing.T) {
	const titleSentinel = "WFTITLE9B4E21"
	// Serve HTML via httptest.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<html><head><title>%s</title></head><body><h1>Test Page</h1><p>This is a test document about Go programming.</p></body></html>`, titleSentinel)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)

	// Set up fake adapter that captures requests and returns a canned answer.
	var capturedReqs []llm.Request
	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "wf1",
			Name:      "web_fetch",
			Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": "What is this page about?"}`, srv.URL)),
		})
	}, func(req llm.Request) llm.Response {
		capturedReqs = append(capturedReqs, req)
		return agenttest.FinalResponse("This page is about Go programming.")
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("The page is about Go programming.")
	})

	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	started := time.Now()
	out, err := sess.ProcessInput(context.Background(), "Fetch the test page", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(out, "Go programming") {
		t.Fatalf("unexpected output: %s", out)
	}

	// Verify the cheap model call used CheapModel().
	if len(capturedReqs) == 0 {
		t.Fatalf("expected at least one cheap model request")
	}
	cheapReq := capturedReqs[0]
	if cheapReq.Model != "gpt-4.1-nano" {
		t.Fatalf("cheap model request used model %q, want %q", cheapReq.Model, "gpt-4.1-nano")
	}
	// Verify the cheap model request includes the question and content.
	var sysTextSb171 strings.Builder
	var userTextSb171 strings.Builder
	for _, m := range cheapReq.Messages {
		if m.Role == "system" {
			sysTextSb171.WriteString(m.Text())
		}
		if m.Role == "user" {
			userTextSb171.WriteString(m.Text())
		}
	}
	sysText := sysTextSb171.String()
	userText := userTextSb171.String()
	if !strings.Contains(sysText, "web content") {
		t.Fatalf("cheap model system prompt missing expected text: %s", sysText)
	}
	if !strings.Contains(userText, "What is this page about?") {
		t.Fatalf("cheap model user message missing question: %s", userText)
	}
	if !strings.Contains(userText, "Test Page") {
		t.Fatalf("cheap model user message missing page content: %s", userText)
	}
	if !strings.Contains(userText, titleSentinel) {
		t.Fatalf("cheap model user message missing <title> %s: %s", titleSentinel, userText)
	}

	rawPath := webFetchRawPath(t, cacheHome, srv.URL, "raw.html", started)
	if _, err := os.Stat(rawPath); os.IsNotExist(err) {
		t.Fatalf("raw.html not found at %s", rawPath)
	}

	mdPath := filepath.Join(filepath.Dir(rawPath), "rendered.md")
	if _, err := os.Stat(mdPath); os.IsNotExist(err) {
		t.Fatalf("rendered.md not found at %s", mdPath)
	}

	// Verify rendered.md contains converted content, not raw HTML.
	mdContent, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("reading rendered.md: %v", err)
	}
	if strings.Contains(string(mdContent), "<h1>") {
		t.Fatalf("rendered.md contains raw HTML tags")
	}
	if !strings.Contains(string(mdContent), "Test Page") {
		t.Fatalf("rendered.md missing page content")
	}
	if !strings.Contains(string(mdContent), titleSentinel) {
		t.Fatalf("rendered.md missing <title> %s: %s", titleSentinel, string(mdContent))
	}
}

func TestWebFetchTool_ResultContainsFilePaths(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(w, `<html><body><h1>Paths Test</h1></body></html>`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "wf1",
			Name:      "web_fetch",
			Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": "test"}`, srv.URL)),
		})
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("answer")
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})

	c := llm.NewClient()
	c.Register(fa)
	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Execute the web_fetch tool directly via the registry so we can inspect the output.
	ctx := context.Background()
	res := sess.reg.ExecuteCall(ctx, sess.env, llm.ToolCallData{
		ID:        "wf1",
		Name:      "web_fetch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": "test"}`, srv.URL)),
	})
	if res.IsError {
		t.Fatalf("web_fetch returned error: %s", res.Output)
	}

	// The tool output should contain file paths and the answer.
	if !strings.Contains(res.Output, "raw_file") {
		t.Fatalf("output missing raw_file key: %s", res.Output)
	}
	if !strings.Contains(res.Output, "markdown_file") {
		t.Fatalf("output missing markdown_file key: %s", res.Output)
	}
	if !strings.Contains(res.Output, "rendered.md") {
		t.Fatalf("output missing rendered.md path: %s", res.Output)
	}
	if !strings.Contains(res.Output, "raw.html") {
		t.Fatalf("output missing raw.html path: %s", res.Output)
	}
	if !strings.Contains(res.Output, "answer") {
		t.Fatalf("output missing answer key: %s", res.Output)
	}
}

func TestWebFetchTool_JSONContent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status": "ok", "data": [1, 2, 3]}`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)

	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{
			ID:        "wf1",
			Name:      "web_fetch",
			Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": "What is the status?"}`, srv.URL)),
		})
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("The status is ok.")
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("Status is ok.")
	})

	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	started := time.Now()
	out, err := sess.ProcessInput(context.Background(), "Check the JSON API", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(out, "ok") {
		t.Fatalf("unexpected output: %s", out)
	}

	// Verify raw.json was written (no rendered.md for JSON).
	rawPath := webFetchRawPath(t, cacheHome, srv.URL, "raw.json", started)
	mdPath := filepath.Join(filepath.Dir(rawPath), "rendered.md")
	if _, err := os.Stat(mdPath); !os.IsNotExist(err) {
		t.Fatalf("rendered.md should not exist for JSON content, but found at %s", mdPath)
	}
}

func TestWebFetchTool_InvalidURL(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	fa := &fakeAdapter{name: "openai"}
	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// Execute web_fetch directly with an invalid scheme.
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "wf1",
		Name:      "web_fetch",
		Arguments: json.RawMessage(`{"url": "ftp://example.com", "question": "test"}`),
	})
	if !res.IsError {
		t.Fatalf("expected error for ftp:// URL, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, "unsupported URL scheme") {
		t.Fatalf("error should mention unsupported scheme: %s", res.Output)
	}
}

func TestWebFetchTool_HTTP404RetriesWithAlternateUserAgent(t *testing.T) {
	const (
		firstBodySentinel = "WF404BODY7A19C2"
		pageSentinel      = "WF404PAGE6E31B8"
		modelSentinel     = "WF404MODEL4D20F5"
		questionSentinel  = "WF404QUESTION9C57A1"
	)
	recoveredHTML := fmt.Sprintf(`<html><body><h1>%s</h1></body></html>`, pageSentinel)
	var requestCount int
	var userAgents []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount++
		userAgents = append(userAgents, r.Header.Get("User-Agent"))
		if requestCount == 1 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, firstBodySentinel)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, recoveredHTML)
	}))
	defer srv.Close()

	dir := t.TempDir()
	cacheHome := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheHome)
	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(modelSentinel)}
	})
	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	started := time.Now()
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "wf1",
		Name:      "web_fetch",
		Arguments: json.RawMessage(fmt.Sprintf(`{"url": %q, "question": %q}`, srv.URL, questionSentinel)),
	})
	if res.IsError {
		t.Fatalf("web_fetch returned error after alternate-UA recovery: %s", res.Output)
	}
	if got := len(fa.Requests()); got != 1 {
		t.Fatalf("model request count = %d, want 1 after successful retry", got)
	}
	if requestCount != 2 {
		t.Fatalf("HTTP request count = %d, want one retry after 404", requestCount)
	}
	if len(userAgents) != 2 || userAgents[0] != "evener/1.0" {
		t.Fatalf("User-Agent sequence = %q, want initial evener/1.0 then alternate", userAgents)
	}
	if !strings.HasPrefix(userAgents[1], "Mozilla/5.0") {
		t.Fatalf("alternate User-Agent = %q, want browser-shaped User-Agent", userAgents[1])
	}
	raw, err := os.ReadFile(webFetchRawPath(t, cacheHome, srv.URL, "raw.html", started))
	if err != nil {
		t.Fatalf("read recovered raw cache: %v", err)
	}
	if got := string(raw); got != recoveredHTML {
		t.Fatalf("raw cache identity mismatch: got %q, want opaque fixture %q", got, recoveredHTML)
	}
}

func TestWebSearch_GoogleSessionRegistersNoFunctionToolAndDispatchesNoSideGrounding(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	profile := withWebSearch(newGeminiProfile("gemini-3-pro"), true)
	if !profile.SupportsWebSearch() {
		t.Fatal("pre-condition: profile must carry WebSearch=true")
	}
	if profile.Protocol() != registry.ProtocolGoogle {
		t.Fatalf("pre-condition: Protocol() = %q, want %q", profile.Protocol(), registry.ProtocolGoogle)
	}

	fa := newFakeAdapter("google", func(req llm.Request) llm.Response {
		return agenttest.CommunicateResponse(true, "answered without side grounding")
	})
	c := llm.NewClient()
	c.Register(fa)

	sess, err := NewSession(c, withTestSessionNamer(c, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.reg.Get("web_search") != nil {
		t.Fatal("ProtocolGoogle session registered legacy web_search function tool")
	}
	for _, td := range sess.ToolDefinitions() {
		if td.Name == "web_search" {
			t.Fatal("ProtocolGoogle session advertised legacy web_search function tool")
		}
	}

	out, err := sess.ProcessInput(context.Background(), "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "answered without side grounding" {
		t.Fatalf("output = %q, want %q", out, "answered without side grounding")
	}

	reqs := fa.Requests()
	if len(reqs) != 1 {
		t.Fatalf("model calls = %d, want 1 (no side Grounding calls)", len(reqs))
	}
	if reqs[0].WebSearch {
		t.Fatal("ProtocolGoogle session set req.WebSearch=true on outbound request")
	}
}

func TestWebSearch_ExpandHistoryOmitsGoogleGroundingAndLegacyToolPairs(t *testing.T) {
	t.Parallel()

	t.Run("restore omits grounded output and unprefixed tool pairs while keeping transcript untouched", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		workDir := t.TempDir()
		sessionID := "google-grounding-restore"

		meta := schema.SessionMeta{
			ID:        sessionID,
			ProfileID: "google",
			Model:     "gemini-3-pro",
			Config:    minimalTestSessionConfig(t).toSnapshot(),
		}
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatalf("SaveSessionMeta: %v", err)
		}

		tpath := schema.SessionTranscriptPath(stateDir, sessionID)

		legacyArgs := json.RawMessage(`{"query":"secret grounded query"}`)
		mcpArgs := json.RawMessage(`{"query":"mcp query"}`)
		pluginArgs := json.RawMessage(`{"query":"plugin query"}`)

		seededTurns := []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("search for go 1.24")),
			{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Go 1.24 was grounded and released."},
						{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{
							Query:   "go 1.24 release",
							Sources: []llm.WebSearchSource{{Title: "Go Blog", URL: "https://go.dev/blog"}},
						}},
					},
				},
				ResponseProvider: "google",
				ResponseProtocol: registry.ProtocolGoogle,
				ResponseModel:    "gemini-3-pro",
			},
			{
				Kind: schema.TurnAssistant,
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentPart{
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:                "ws-legacy-1",
								Name:              "web_search",
								Arguments:         legacyArgs,
								ArgumentsSpelling: llm.Spelling(`{ "query" : "secret grounded query" }`),
								RawArguments:      "raw-ws-bytes",
								Type:              "function",
							},
						},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "ws-mcp-1",
								Name:      "mcp__srv__web_search",
								Arguments: mcpArgs,
								Type:      "function",
							},
						},
						{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "ws-plugin-1",
								Name:      "plugin_foo_web_search",
								Arguments: pluginArgs,
								Type:      "function",
							},
						},
					},
				},
				ResponseProvider: "google",
				ResponseProtocol: registry.ProtocolGoogle,
				ResponseModel:    "gemini-3-pro",
			},
			schema.NewTurn(schema.TurnToolResults, llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
						ToolCallID: "ws-legacy-1",
						Name:       "web_search",
						Content:    "secret grounded web search result",
					}},
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
						ToolCallID: "ws-mcp-1",
						Name:       "mcp__srv__web_search",
						Content:    "mcp output",
					}},
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
						ToolCallID: "ws-plugin-1",
						Name:       "plugin_foo_web_search",
						Content:    "plugin output",
					}},
				},
			}),
		}
		transcripttest.SeedTranscript(t, stateDir, meta, seededTurns...)

		prefixBytes, err := os.ReadFile(tpath)
		if err != nil {
			t.Fatalf("ReadFile before restore: %v", err)
		}

		fa := newFakeAdapter("google", func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "follow-up ok")
		})
		c := llm.NewClient()
		c.Register(fa)

		profile := withTestSessionNamer(c, newGeminiProfile("gemini-3-pro"))
		restored, err := RestoreSessionFromMetaWithConfig(c, profile, execenv.NewLocalExecutionEnvironment(workDir), meta, RestoreSessionConfig{
			StateDir: stateDir,
			testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer restored.Close()

		if _, err := restored.ProcessInput(context.Background(), "follow up", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}

		reqs := fa.Requests()
		if len(reqs) != 1 {
			t.Fatalf("model calls = %d, want 1", len(reqs))
		}
		msgs := reqs[0].Messages

		var sawOmittedGroundedText, sawOmittedToolArgs, sawOmittedToolResult bool
		var sawMCPArgs, sawMCPResult, sawPluginArgs, sawPluginResult bool
		for _, msg := range msgs {
			for _, p := range msg.Content {
				switch p.Kind {
				case llm.ContentWebSearch:
					t.Fatal("outbound replay still contained ContentWebSearch from ProtocolGoogle turn")
				case llm.ContentText:
					if p.Text == "Go 1.24 was grounded and released." {
						t.Fatal("outbound replay leaked original grounded ProtocolGoogle assistant text")
					}
					if msg.Role == llm.RoleAssistant && strings.TrimSpace(p.Text) != "" && p.Text != "follow-up ok" {
						sawOmittedGroundedText = true
					}
				case llm.ContentToolCall:
					if p.ToolCall == nil {
						continue
					}
					switch p.ToolCall.Name {
					case "web_search":
						var argObj map[string]any
						if err := json.Unmarshal(p.ToolCall.Arguments, &argObj); err != nil || len(argObj) == 0 {
							t.Fatalf("expected non-empty JSON object for omitted web_search args, got %s (err=%v)", string(p.ToolCall.Arguments), err)
						}
						if bytes.Contains(p.ToolCall.Arguments, []byte("go 1.24")) || argObj["query"] != nil {
							t.Fatalf("outbound replay leaked original web_search arguments: %s", string(p.ToolCall.Arguments))
						}
						if p.ToolCall.ArgumentsSpelling != "" || p.ToolCall.RawArguments != "" {
							t.Fatalf("expected cleared ArgumentsSpelling/RawArguments, got spelling=%q raw=%q", p.ToolCall.ArgumentsSpelling, p.ToolCall.RawArguments)
						}
						sawOmittedToolArgs = true
					case "mcp__srv__web_search":
						if string(p.ToolCall.Arguments) != string(mcpArgs) {
							t.Fatalf("mcp__srv__web_search args mutated: %s", string(p.ToolCall.Arguments))
						}
						sawMCPArgs = true
					case "plugin_foo_web_search":
						if string(p.ToolCall.Arguments) != string(pluginArgs) {
							t.Fatalf("plugin_foo_web_search args mutated: %s", string(p.ToolCall.Arguments))
						}
						sawPluginArgs = true
					}
				case llm.ContentToolResult:
					if p.ToolResult == nil {
						continue
					}
					switch p.ToolResult.ToolCallID {
					case "ws-legacy-1":
						contentStr, ok := p.ToolResult.Content.(string)
						if !ok || strings.TrimSpace(contentStr) == "" || strings.Contains(contentStr, "secret grounded web search result") {
							t.Fatalf("expected non-empty omitted web_search result without original grounded payload, got %#v", p.ToolResult.Content)
						}
						sawOmittedToolResult = true
					case "ws-mcp-1":
						if p.ToolResult.Content != "mcp output" {
							t.Fatalf("mcp__srv__web_search result mutated: %#v", p.ToolResult.Content)
						}
						sawMCPResult = true
					case "ws-plugin-1":
						if p.ToolResult.Content != "plugin output" {
							t.Fatalf("plugin_foo_web_search result mutated: %#v", p.ToolResult.Content)
						}
						sawPluginResult = true
					}
				}
			}
		}
		if !sawOmittedGroundedText || !sawOmittedToolArgs || !sawOmittedToolResult {
			t.Fatalf("missing expected omissions: text=%v args=%v result=%v", sawOmittedGroundedText, sawOmittedToolArgs, sawOmittedToolResult)
		}
		if !sawMCPArgs || !sawMCPResult || !sawPluginArgs || !sawPluginResult {
			t.Fatalf("prefixed tools were not preserved: mcp=(%v,%v) plugin=(%v,%v)", sawMCPArgs, sawMCPResult, sawPluginArgs, sawPluginResult)
		}

		afterBytes, err := os.ReadFile(tpath)
		if err != nil {
			t.Fatalf("ReadFile after restore: %v", err)
		}
		if !bytes.HasPrefix(afterBytes, prefixBytes) {
			t.Fatal("transcript prefix on disk was modified; historical turns must remain untouched on disk")
		}
	})

	t.Run("ResultToolName web_search preserved on Google session and replay", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		profile := withWebSearch(newGeminiProfile("gemini-3-pro"), true)
		fa := newFakeAdapter("google",
			func(req llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "res-ws-1",
					Name:      "web_search",
					Arguments: json.RawMessage(`{"content":"final result","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`),
				})
			},
			func(req llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "res-ws-2",
					Name:      "web_search",
					Arguments: json.RawMessage(`{"content":"second result","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`),
				})
			},
		)
		c := llm.NewClient()
		c.Register(fa)
		sess, err := NewSession(c, withTestSessionNamer(c, profile), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
			StateDir:       stateDir,
			ResultToolName: "web_search",
			testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		})
		if err != nil {
			t.Fatalf("NewSession with ResultToolName=web_search on Google: %v", err)
		}
		defer sess.Close()
		requireResultToolShape(t, sess, "web_search")

		out1, err := sess.ProcessInput(context.Background(), "turn 1", nil)
		if err != nil {
			t.Fatalf("turn 1: %v", err)
		}
		if out1 != "final result" {
			t.Fatalf("turn 1 output = %q", out1)
		}
		out2, err := sess.ProcessInput(context.Background(), "turn 2", nil)
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}
		if out2 != "second result" {
			t.Fatalf("turn 2 output = %q", out2)
		}

		reqs := fa.Requests()
		if len(reqs) != 2 {
			t.Fatalf("requests = %d, want 2", len(reqs))
		}
		var preservedCall bool
		for _, m := range reqs[1].Messages {
			for _, p := range m.Content {
				if p.Kind == llm.ContentToolCall && p.ToolCall != nil && p.ToolCall.ID == "res-ws-1" {
					if string(p.ToolCall.Arguments) == `{"content":"final result","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}` {
						preservedCall = true
					}
				}
			}
		}
		if !preservedCall {
			t.Fatal("SessionConfig{ResultToolName: web_search} call arguments were unexpectedly redacted on replay")
		}
	})
}

// A fork_context delegate pins the displays its inherited transcript records
// while gaining no authoring surface: the delegate's recorded reads and an
// aside from the delegate replay the display, and the delegate's own pin
// keeps it readable after the parent releases its pin. Drafts stay exclusive
// to eligible roots, so the delegate holds the pin but never a draft file.
func TestDelegateForkContextInheritsDisplayPins(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	if err := env.BindAppsDir(root.stateDir, "sessions/"+root.id+"/apps"); err != nil {
		t.Fatal(err)
	}
	path := "a/b.html"
	src := filepath.Join(env.AppsDir(), path)
	if err := os.MkdirAll(filepath.Dir(src), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("blue"), 0600); err != nil {
		t.Fatal(err)
	}
	published, err := displayHTMLTool(root.stateDir, root.id, callIDFromContext).Exec(context.WithValue(t.Context(), ctxToolCallID, "call1"), env, map[string]any{"path": path})
	if err != nil {
		t.Fatal(err)
	}
	result := published.(tool.StateResult)
	if result.IsError {
		t.Fatal(result)
	}
	display := result.State.(htmlapps.Display)
	root.appendTurn(schema.TurnAssistant, forkContextToolCall("call1", "display_html"))
	root.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "display_html", ToolCallID: "call1", ToolState: json.RawMessage(result.Output)}}}})
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("child-result-sentinel") }))
	delegate := root.createDelegate(context.Background(), delegateArgs{Task: "child-unit-sentinel", ForkContext: true, DelegationAllowance: new(0)})
	if delegate.Err != nil {
		t.Fatal(delegate.Err)
	}
	sub := root.getSub(delegate.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	testwait.Receive(t, "the child to complete", done)
	if _, b, err := htmlapps.ReadRecorded(t.Context(), root.stateDir, delegate.ChildSessionID, display.DisplayID); err != nil || string(b) != "blue" {
		t.Fatalf("delegate recorded read = %q, %v; want the pinned display's bytes", b, err)
	}
	aside, err := AsideSession(root.stateDir, delegate.ChildSessionID)
	if err != nil {
		t.Fatalf("aside from delegate: %v", err)
	}
	if _, b, err := htmlapps.ReadRecorded(t.Context(), root.stateDir, aside, display.DisplayID); err != nil || string(b) != "blue" {
		t.Fatalf("aside recorded read = %q, %v; want the replayed display's bytes", b, err)
	}
	if _, err := os.Stat(filepath.Join(schema.SessionWorkDir(root.stateDir, delegate.ChildSessionID), "apps", path)); !os.IsNotExist(err) {
		t.Fatalf("delegate holds an editable draft: %v", err)
	}
	if sub.sess.reg.Get("display_html") != nil {
		t.Fatal("delegate gained the display_html authoring tool")
	}
	if err := htmlapps.ReleaseSession(t.Context(), root.stateDir, root.id); err != nil {
		t.Fatal(err)
	}
	if _, b, err := htmlapps.ReadRecorded(t.Context(), root.stateDir, delegate.ChildSessionID, display.DisplayID); err != nil || string(b) != "blue" {
		t.Fatalf("delegate recorded read after parent release = %q, %v", b, err)
	}
	if _, err := AsideSession(root.stateDir, delegate.ChildSessionID); err != nil {
		t.Fatalf("aside from delegate after parent release: %v", err)
	}
}

func TestForkKeepsHealthyHTMLDisplay(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}, MaxSubagentDepth: 1, ForceRealIO: true}
	parent := newSession(t, withDir(workspace), withConfig(cfg), withSteps(
		fixedStep(agenttest.ToolCallResponse(
			mkToolCall("good", "display_html", map[string]any{"path": "good.html", "intent": "Preview"}),
			mkToolCall("empty", "display_html", map[string]any{"path": "empty.html", "intent": "Preview"}),
			mkToolCall("older", "display_html", map[string]any{"path": "bad.html", "intent": "Preview"}),
		)), replyStep("first"),
		fixedStep(agenttest.ToolCallResponse(mkToolCall("bad", "display_html", map[string]any{"path": "bad.html", "intent": "Preview"}))),
		replyStep("parent"), replyStep("intact child"), replyStep("missing source child"),
	))
	apps := filepath.Join(schema.SessionWorkDir(state, parent.id), "apps")
	writeTestFile(t, filepath.Join(apps, "good.html"), "<p>1</p>")
	writeTestFile(t, filepath.Join(apps, "empty.html"), "")
	writeTestFile(t, filepath.Join(apps, "bad.html"), "<p>0</p>")
	if _, err := parent.ProcessInput(tripwireCtx(t), "first", nil); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(apps, "bad.html"), "<p>2</p>")
	if _, err := parent.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
		t.Fatal(err)
	}
	entries := transcriptEntries(t, parent)
	var good, empty, older, bad htmlapps.Display
	for call, d := range map[string]*htmlapps.Display{"good": &good, "empty": &empty, "older": &older, "bad": &bad} {
		r, ok := findToolResultInEntries(entries, call)
		if err := json.Unmarshal(r.ToolState, d); !ok || r.IsError || err != nil {
			t.Fatalf("display %s: %+v, %v", call, r, err)
		}
	}
	checkSnapshot := func(t *testing.T, session string, d htmlapps.Display, want string) {
		t.Helper()
		if got, b, err := htmlapps.ReadRecorded(t.Context(), state, session, d.DisplayID); err != nil || got != d || string(b) != want {
			t.Fatalf("%s snapshot %s = %+v, %q, %v", session, d.Path, got, b, err)
		}
	}
	checkChildren := func(t *testing.T, missing bool) []string {
		var children []string
		checkPins := func(t *testing.T, child string) {
			children = append(children, child)
			checkSnapshot(t, child, good, "<p>1</p>")
			checkSnapshot(t, child, empty, "")
			checkSnapshot(t, child, older, "<p>0</p>")
			if !missing {
				checkSnapshot(t, child, bad, "<p>2</p>")
			} else if _, b, err := htmlapps.ReadRecorded(t.Context(), state, child, bad.DisplayID); !errors.Is(err, htmlapps.ErrStorage) || b != nil {
				t.Fatalf("unavailable snapshot = %q, %v", b, err)
			}
		}
		t.Run("Aside", func(t *testing.T) {
			child, err := AsideSession(state, parent.id)
			if err != nil {
				t.Fatal(err)
			}
			checkPins(t, child)
			apps := filepath.Join(schema.SessionWorkDir(state, child), "apps")
			for path, want := range map[string]string{good.Path: "<p>1</p>", empty.Path: "", bad.Path: "<p>2</p>"} {
				b, err := os.ReadFile(filepath.Join(apps, path))
				if missing && path == bad.Path {
					if !os.IsNotExist(err) {
						t.Fatalf("substitute draft = %q, %v", b, err)
					}
				} else if err != nil || string(b) != want {
					t.Fatalf("Aside draft %q = %q, %v", path, b, err)
				}
			}
		})
		t.Run("fork_context", func(t *testing.T) {
			d := parent.createDelegate(t.Context(), delegateArgs{Task: "child", ForkContext: true, DelegationAllowance: new(0)})
			if d.Err != nil {
				t.Fatal(d.Err)
			}
			sub := parent.getSub(d.ChildSessionID)
			waitSubagentRun(t, sub)
			checkPins(t, d.ChildSessionID)
			if _, err := os.Stat(filepath.Join(schema.SessionWorkDir(state, d.ChildSessionID), "apps")); !os.IsNotExist(err) || sub.sess.reg.Get("display_html") != nil {
				t.Fatalf("delegate gained authoring access: apps stat = %v", err)
			}
		})
		return children
	}
	checkSnapshot(t, parent.id, bad, "<p>2</p>")
	t.Run("intact", func(t *testing.T) { checkChildren(t, false) })
	t.Run("missing", func(t *testing.T) {
		// Confine the loss to the loose object named by this test's pinned source.
		repo := filepath.Join(state, "html-apps.git")
		ref := "refs/evener/displays/" + parent.id + "/" + bad.DisplayID
		oid := gittest.Run(t, repo, "rev-parse", "--verify", ref+":source.html")
		if oid != bad.BlobOID || oid == good.BlobOID {
			t.Fatalf("unexpected source object %s", oid)
		}
		store, err := os.OpenRoot(repo)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.Close() }()
		object := filepath.Join("objects", oid[:2], oid[2:])
		if info, err := store.Lstat(object); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("loose source %s: %v, %v", object, info, err)
		}
		if err := store.Rename(object, "saved-source"); err != nil {
			t.Fatal(err)
		}
		var pinned htmlapps.Display
		raw := gittest.Run(t, repo, "cat-file", "blob", ref+":display.json")
		if err := json.Unmarshal([]byte(raw), &pinned); err != nil || pinned != bad {
			t.Fatalf("parent pin = %+v, %v", pinned, err)
		}
		if _, _, err := htmlapps.ReadRecorded(t.Context(), state, parent.id, bad.DisplayID); !errors.Is(err, htmlapps.ErrStorage) {
			t.Fatalf("missing source read = %v", err)
		}
		checkSnapshot(t, parent.id, good, "<p>1</p>")
		children := checkChildren(t, true)
		tree := gittest.Run(t, repo, "rev-parse", "--verify", ref)
		for _, child := range children {
			if got := gittest.Run(t, repo, "rev-parse", "--verify", "refs/evener/displays/"+child+"/"+bad.DisplayID); got != tree {
				t.Fatalf("child tree = %s, want %s", got, tree)
			}
		}
		if err := htmlapps.ReleaseSession(t.Context(), state, parent.id); err != nil {
			t.Fatal(err)
		}
		if err := store.Rename("saved-source", object); err != nil {
			t.Fatal(err)
		}
		for _, child := range children {
			checkSnapshot(t, child, bad, "<p>2</p>")
		}
	})
}

func TestForkPreservesLeadingSpaceInHTMLDraftNames(t *testing.T) {
	t.Parallel()
	workspace, state := t.TempDir(), t.TempDir()
	var apps string
	drafts := []struct{ id, path, body string }{
		{"spaced", " chart.html", "<p>1</p>"},
		{"plain", "chart.html", "<p>2</p>"},
		{"nested", " plots.html/detail.html", "<p>3</p>"},
		{"file", "plots.html", "<p>4</p>"},
	}
	var steps []func(llm.Request) llm.Response
	for _, d := range drafts {
		steps = append(steps, func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(mkToolCall("write_"+d.id, "write_file", map[string]any{
				"file_path": filepath.Join(apps, d.path), "content": d.body, "intent": "Write draft",
			}))
		}, func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(mkToolCall(d.id, "display_html", map[string]any{"path": d.path, "intent": "Preview draft"}))
		})
	}
	steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	cfg := SessionConfig{StateDir: state, Project: identifier.Project{ID: "project", CanonicalPath: workspace}}
	s := newSession(t, withDir(workspace), withConfig(cfg), withSteps(steps...))
	apps = s.currentEnv().(*execenv.LocalExecutionEnvironment).AppsDir()
	if !filepath.IsAbs(apps) {
		t.Fatalf("authoring root = %q", apps)
	}
	if _, err := s.ProcessInput(tripwireCtx(t), "preview", nil); err != nil {
		t.Fatal(err)
	}
	s.appendTurn(schema.TurnUserInput, llm.User("fork here"))
	s.Close()
	entries := transcripttest.ReadPersistedEntries(t, state, s.id)
	child, err := ForkSession(state, s.id, len(entries), "forked task", "")
	if err != nil {
		t.Fatal(err)
	}
	childApps := filepath.Join(schema.SessionWorkDir(state, child), "apps")
	for _, d := range drafts {
		if b, err := os.ReadFile(filepath.Join(apps, d.path)); err != nil || string(b) != d.body {
			t.Fatalf("parent draft %q = %q, %v", d.path, b, err)
		}
		r, ok := findToolResultInEntries(entries, d.id)
		var published htmlapps.Display
		if err := json.Unmarshal(r.ToolState, &published); !ok || r.IsError || err != nil {
			t.Fatalf("publish %q: %+v, %v", d.path, r, err)
		}
		display, b, err := htmlapps.ReadRecorded(t.Context(), state, child, published.DisplayID)
		if err != nil || display.Path != d.path || string(b) != d.body {
			t.Fatalf("child snapshot %s = %q: %q, %v", d.id, display.Path, b, err)
		}
		if draft, err := os.ReadFile(filepath.Join(childApps, d.path)); err != nil || string(draft) != d.body {
			t.Errorf("child draft %q = %q, %v; pinned bytes = %q", d.path, draft, err, b)
		}
	}
}

// TestForkInheritsFileDirectoryCollision proves that pins recorded in both
// publish orders of a.html and a.html/b.html — each publish individually
// valid against the real storage — still fork: replaying the retained
// displays must not fail when the source replaced a file with a directory or
// the other way around.
func TestForkInheritsFileDirectoryCollision(t *testing.T) {
	t.Parallel()
	for _, order := range []struct{ first, second string }{
		{"a.html", "a.html/b.html"},
		{"a.html/b.html", "a.html"},
		// Case-insensitive volumes treat these as one file, so the
		// replayed older pin must not clobber the newer draft's bytes.
		{"Chart.html", "chart.html"},
		{"chart.html", "Chart.html"},
		{"a.html", "a.html/sub/b.html"},
		{"a.html/sub/b.html", "a.html"},
	} {
		root := t.TempDir()
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		if err := env.BindAppsDir(root, "sessions/parent/apps"); err != nil {
			t.Fatal(err)
		}
		rt := displayHTMLTool(root, "parent", callIDFromContext)
		publish := func(path string) (llm.ContentPart, htmlapps.Display) {
			src := filepath.Join(env.AppsDir(), path)
			if err := os.MkdirAll(filepath.Dir(src), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, []byte(path), 0600); err != nil {
				t.Fatal(err)
			}
			v, err := rt.Exec(context.WithValue(t.Context(), ctxToolCallID, "call_"+path), env, map[string]any{"path": path})
			if err != nil {
				t.Fatal(err)
			}
			res := v.(tool.StateResult)
			if res.IsError {
				t.Fatalf("publish %s: %s", path, res.Output)
			}
			if err := os.RemoveAll(filepath.Join(env.AppsDir(), "a.html")); err != nil {
				t.Fatal(err)
			}
			var d htmlapps.Display
			if err := json.Unmarshal([]byte(res.Output), &d); err != nil {
				t.Fatal(err)
			}
			return llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "display_html", ToolCallID: "call_" + path, ToolState: json.RawMessage(res.Output)}}, d
		}
		first, d1 := publish(order.first)
		second, d2 := publish(order.second)
		entry := transcript.Entry{Turn: schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{first, second}})}
		if err := schema.SaveSessionMeta(root, schema.SessionMeta{ID: "parent", ProfileID: "openai", Model: "gpt-5.2", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		transcripttest.SeedTranscript(t, root, schema.SessionMeta{ID: "parent"},
			entry.Turn, schema.NewTurn(schema.TurnUserInput, llm.User("fork me")))
		child, err := ForkSession(root, "parent", 2, "forked task", "")
		if err != nil {
			t.Fatalf("fork with pins %s then %s: %v", order.first, order.second, err)
		}
		for _, d := range []htmlapps.Display{d1, d2} {
			if _, b, err := htmlapps.ReadRecorded(t.Context(), root, child, d.DisplayID); err != nil || string(b) != d.Path {
				t.Errorf("child pin %s: read %q, err %v", d.DisplayID, b, err)
			}
		}
		apps := filepath.Join(schema.SessionWorkDir(root, child), "apps")
		seeded, err := os.ReadFile(filepath.Join(apps, order.second))
		if err != nil || string(seeded) != order.second {
			t.Errorf("child editable %s = %q, err %v; want the latest draft's bytes", order.second, seeded, err)
		}
	}
}

// Core tool schemas must never carry a oneOf combinator: schemagen generates
// arguments directly from each core tool's schema without branch splitting,
// OpenAI strict tool projection refuses to certify schemas containing oneOf
// (downgrading strict enforcement to false), and Anthropic strips root-level
// oneOf constraints from input_schema.
func TestCoreToolSchemasOmitOneOfAndProjectAcrossProviders(t *testing.T) {
	t.Parallel()
	defs := coreToolSchemaDefs(t)
	if len(defs) == 0 {
		t.Fatal("coreToolSchemaDefs returned no tools")
	}

	for _, td := range defs {
		if path, found := findSchemaKeyword(td.params, "oneOf", td.name); found {
			t.Errorf("core tool %q carries disallowed oneOf combinator at %s", td.name, path)
		}
	}
	strictSample := cloneJSONMap(t, tool.DefWriteFile().Parameters)

	r := loadOfflineRegistry(t)
	responsesRes, err := r.Resolve("openai/gpt-5.2")
	if err != nil {
		t.Fatalf("Resolve(openai/gpt-5.2): %v", err)
	}
	chatRes, err := r.Resolve("openai/gpt-4.1")
	if err != nil {
		t.Fatalf("Resolve(openai/gpt-4.1): %v", err)
	}
	anthropicRes, err := r.Resolve("anthropic/claude-opus-4-5")
	if err != nil {
		t.Fatalf("Resolve(anthropic/claude-opus-4-5): %v", err)
	}

	baseTool := llm.ToolDefinition{
		Name:        "probe_tool",
		Description: "probe",
		Parameters:  strictSample,
	}

	// Baseline: without oneOf, both OpenAI strict routes certify the tool as
	// strict:true, and Anthropic leaves its root schema untouched.
	if strict := responsesToolStrictFlag(t, baseTool, responsesRes); !strict {
		t.Fatal("baseline strict tool was not certified strict:true on OpenAI Responses")
	}
	if strict := chatCompletionsToolStrictFlag(t, baseTool, chatRes); !strict {
		t.Fatal("baseline strict tool was not certified strict:true on OpenAI Chat Completions")
	}
	if _, changed := (&anthropic.Protocol{}).EmitToolSchemas([]llm.ToolDefinition{baseTool}, anthropicRes); changed {
		t.Fatal("baseline strict tool was unexpectedly rewritten by Anthropic EmitToolSchemas")
	}

	rootOneOf := cloneJSONMap(t, strictSample)
	rootOneOf["oneOf"] = []any{
		map[string]any{"type": "object", "required": []any{"file_path"}},
		map[string]any{"type": "object", "required": []any{"content"}},
	}
	if _, found := findSchemaKeyword(rootOneOf, "oneOf", "probe_tool"); !found {
		t.Fatal("findSchemaKeyword missed root oneOf")
	}

	// Positive control: adding a required combined-enum property stays strict:true
	// across both OpenAI projections, isolating oneOf as the sole rejection cause.
	enumControl := cloneJSONMap(t, strictSample)
	enumControl["properties"].(map[string]any)["mode"] = map[string]any{
		"type": "string",
		"enum": []any{"fast", "full"},
	}
	enumControl["required"] = []any{"file_path", "content", "mode"}
	controlTool := llm.ToolDefinition{Name: "probe_tool", Description: "probe", Parameters: enumControl}
	if !responsesToolStrictFlag(t, controlTool, responsesRes) || !chatCompletionsToolStrictFlag(t, controlTool, chatRes) {
		t.Fatal("combined-enum control tool was not certified strict:true")
	}

	nestedOneOf := cloneJSONMap(t, enumControl)
	nestedOneOf["properties"].(map[string]any)["mode"].(map[string]any)["oneOf"] = []any{
		map[string]any{"type": "string", "enum": []any{"fast"}},
		map[string]any{"type": "string", "enum": []any{"full"}},
	}
	if _, found := findSchemaKeyword(nestedOneOf, "oneOf", "probe_tool"); !found {
		t.Fatal("findSchemaKeyword missed nested property oneOf")
	}

	for name, mutated := range map[string]map[string]any{
		"root_oneOf":   rootOneOf,
		"nested_oneOf": nestedOneOf,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			candidate := llm.ToolDefinition{
				Name:        "probe_tool",
				Description: "probe",
				Parameters:  mutated,
			}
			if strict := responsesToolStrictFlag(t, candidate, responsesRes); strict {
				t.Fatalf("%s was certified strict:true on OpenAI Responses; strict projection must reject oneOf", name)
			}
			if strict := chatCompletionsToolStrictFlag(t, candidate, chatRes); strict {
				t.Fatalf("%s was certified strict:true on OpenAI Chat Completions; strict projection must reject oneOf", name)
			}
		})
	}

	// Anthropic specifically rejects root-level oneOf on input_schema, so its
	// projection strips the root combinator instead of passing the schema untouched.
	emitted, changed := (&anthropic.Protocol{}).EmitToolSchemas([]llm.ToolDefinition{{
		Name:        "probe_tool",
		Description: "probe",
		Parameters:  rootOneOf,
	}}, anthropicRes)
	if !changed || len(emitted) != 1 {
		t.Fatalf("Anthropic EmitToolSchemas(root_oneOf) = (len=%d, changed=%v), want (1, true)", len(emitted), changed)
	}
	if _, stillHasOneOf := emitted[0].Parameters["oneOf"]; stillHasOneOf {
		t.Fatal("Anthropic EmitToolSchemas retained root oneOf")
	}
}

func findSchemaKeyword(node any, want, path string) (string, bool) {
	switch x := node.(type) {
	case map[string]any:
		if _, ok := x[want]; ok {
			return path + "." + want, true
		}
		for _, mapKey := range []string{"properties", "$defs", "patternProperties"} {
			if children, ok := x[mapKey].(map[string]any); ok {
				for k, child := range children {
					if hit, found := findSchemaKeyword(child, want, path+"."+mapKey+"."+k); found {
						return hit, true
					}
				}
			}
		}
		for _, singleKey := range []string{"items", "additionalProperties", "not"} {
			if child, ok := x[singleKey]; ok {
				if hit, found := findSchemaKeyword(child, want, path+"."+singleKey); found {
					return hit, true
				}
			}
		}
		for _, listKey := range []string{"anyOf", "oneOf", "allOf", "prefixItems"} {
			if list, ok := x[listKey]; ok {
				if hit, found := findSchemaKeyword(list, want, path+"."+listKey); found {
					return hit, true
				}
			}
		}
	case []any:
		for i, item := range x {
			if hit, found := findSchemaKeyword(item, want, path); found {
				_ = i
				return hit, true
			}
		}
	case []map[string]any:
		for _, item := range x {
			if hit, found := findSchemaKeyword(item, want, path); found {
				return hit, true
			}
		}
	}
	return "", false
}

func cloneJSONMap(t *testing.T, in map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	var out map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("unmarshal schema: %v", err)
	}
	return out
}

func responsesToolStrictFlag(t *testing.T, td llm.ToolDefinition, res registry.Resolved) bool {
	t.Helper()
	req := llm.ShapeRequest(llm.Request{
		Model:    res.ModelID,
		Tools:    []llm.ToolDefinition{td},
		Messages: []llm.Message{llm.User("probe")},
	}, res)
	body, err := (&responses.Protocol{}).BuildBody(req, res)
	if err != nil {
		t.Fatalf("responses BuildBody: %v", err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal responses body: %v", err)
	}
	var wire struct {
		Tools []struct {
			Name   string `json:"name"`
			Strict *bool  `json:"strict"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode responses body: %v", err)
	}
	for _, tool := range wire.Tools {
		if tool.Name == td.Name {
			return tool.Strict != nil && *tool.Strict
		}
	}
	t.Fatalf("tool %q missing from responses wire tools", td.Name)
	return false
}

func chatCompletionsToolStrictFlag(t *testing.T, td llm.ToolDefinition, res registry.Resolved) bool {
	t.Helper()
	req := llm.ShapeRequest(llm.Request{
		Model:    res.WireID,
		Tools:    []llm.ToolDefinition{td},
		Messages: []llm.Message{llm.User("probe")},
	}, res)
	body, err := (&chatcompletions.Protocol{}).BuildBody(req, res)
	if err != nil {
		t.Fatalf("chatcompletions BuildBody: %v", err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal chatcompletions body: %v", err)
	}
	var wire struct {
		Tools []struct {
			Function struct {
				Name   string `json:"name"`
				Strict *bool  `json:"strict"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatalf("decode chatcompletions body: %v", err)
	}
	for _, tool := range wire.Tools {
		if tool.Function.Name == td.Name {
			return tool.Function.Strict != nil && *tool.Function.Strict
		}
	}
	t.Fatalf("tool %q missing from chatcompletions wire tools", td.Name)
	return false
}

func TestPublishHTMLToolAndForkPin(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	if err := env.BindAppsDir(root, "sessions/parent/apps"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.CloseAppsDir)
	parent := "parent"
	child := "fork"
	type callIDKey struct{}
	rt := displayHTMLTool(root, parent, func(ctx context.Context) string { return ctx.Value(callIDKey{}).(string) })
	path := "a/b.html"
	src := filepath.Join(env.AppsDir(), path)
	if err := os.Mkdir(filepath.Dir(src), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(call, path string) tool.StateResult {
		t.Helper()
		v, err := rt.Exec(context.WithValue(t.Context(), callIDKey{}, call), env, map[string]any{"path": path})
		if err != nil {
			t.Fatal(err)
		}
		return v.(tool.StateResult)
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(src, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("blue")
	result := run("call1", path)
	if result.IsError {
		t.Fatal(result)
	}
	d := result.State.(htmlapps.Display)
	var model htmlapps.Display
	if err := json.Unmarshal([]byte(result.Output), &model); err != nil || model != d {
		t.Fatal(model, err)
	}
	write("pink")
	if replay := run("call1", path); replay.State != d || replay.Output != result.Output || replay.IsError {
		t.Fatalf("replayed display = %+v, want %+v", replay, result)
	}
	pink := run("call2", path).State.(htmlapps.Display)
	if pink.BlobOID == d.BlobOID {
		t.Fatal("edit not captured")
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "other"), src); err != nil {
		t.Fatal(err)
	}
	fail := run("call3", path)
	if !fail.IsError || fail.State != nil {
		t.Fatal(fail)
	}
	entry := transcript.Entry{Turn: schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "display_html", ToolCallID: "call1", ToolState: json.RawMessage(result.Output)}}}})}
	transcripttest.SeedTranscript(t, root, schema.SessionMeta{ID: parent}, entry.Turn)
	if err := branch.InheritHTMLDisplays(root, parent, child, []transcript.Entry{entry}, true); err != nil {
		t.Fatal(err)
	}
	apps := filepath.Join(schema.SessionWorkDir(root, child), "apps")
	fi, err := os.Stat(apps)
	if err != nil || fi.Mode().Perm() != 0700 {
		t.Fatal(fi, err)
	}
	file, err := os.ReadFile(filepath.Join(apps, path))
	if err != nil || string(file) != "blue" {
		t.Fatal(string(file), err)
	}
	if err = htmlapps.ReleaseSession(t.Context(), root, parent); err != nil {
		t.Fatal(err)
	}
	if _, _, err = htmlapps.Read(t.Context(), root, parent, d.DisplayID); !errors.Is(err, htmlapps.ErrStorage) {
		t.Fatal(err)
	}
	if _, _, err = htmlapps.Read(t.Context(), root, child, pink.DisplayID); err == nil {
		t.Fatal("fork retained display beyond cut")
	}
	if _, b, err := htmlapps.Read(t.Context(), root, child, d.DisplayID); err != nil || string(b) != "blue" {
		t.Fatal(string(b), err)
	}
}

func TestDisplayFailureReasons(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err    error
		reason string
	}{
		{htmlapps.ErrInvalid, "invalid_input"},
		{htmlapps.ErrOwner, "unavailable_owner"},
		{&sandbox.DeniedError{}, "denied_access"},
		{&fs.PathError{Err: fs.ErrPermission}, "denied_access"},
		{&fs.PathError{Err: fs.ErrNotExist}, "source_disappeared"},
		{htmlapps.ErrChanged, "source_changed"},
		{htmlapps.ErrOversized, "oversized_content"},
		{htmlapps.ErrStorage, "storage_failure"},
	} {
		result := displayFailure(tc.err)
		var failure struct{ Reason, Hint string }
		if err := json.Unmarshal([]byte(result.Output), &failure); err != nil {
			t.Fatal(err)
		}
		if !result.IsError || result.State != nil || failure.Reason != tc.reason || failure.Hint == "" {
			t.Errorf("display failure for %v = %+v, want %q and no state", tc.err, result, tc.reason)
		}
	}
}
