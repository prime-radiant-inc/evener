package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/transcripttool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestSessionActivityBackgroundEligibilityMatchesPagesAndCounts(t *testing.T) {
	t.Parallel()
	stateDir, id := t.TempDir(), "eligiblejobs"
	savePastActivityMeta(t, stateDir, id, "Root")
	if err := os.MkdirAll(jobsDir(stateDir, id), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.Open(filepath.Join(jobsDir(stateDir, id), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for i, background := range []bool{true, false, true, false, true} {
		raw := fmt.Sprintf(`{"kind":"job_started","job_id":"job_%d","type":"shell","owner_session_id":%q,"started_at":"2026-10-03T12:00:00Z","background":%t}`, i, id, background)
		var event jobstore.Event
		if err := json.Unmarshal([]byte(raw), &event); err != nil {
			t.Fatal(err)
		}
		if err := store.Append(event); err != nil {
			t.Fatal(err)
		}
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id), Limit: 2}
	seen := make(map[string]bool)
	complete := false
	for attempt := range 20 {
		page, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
		if err != nil {
			t.Fatal(err)
		}
		if attempt == 0 && len(page.Jobs) != 2 {
			t.Errorf("small first page capacity = %d, want two eligible rows", len(page.Jobs))
		}
		for _, row := range page.Jobs {
			if !row.Background || seen[row.JobID] {
				t.Errorf("unclassified or duplicate row: %+v", row)
			}
			seen[row.JobID] = true
		}
		if page.Page.Complete {
			complete = true
			break
		}
		if page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor {
			t.Fatalf("incomplete page has no advancing continuation: %+v", page.Page)
		}
		params.Cursor = page.Page.NextCursor
	}
	if !complete || len(seen) != 3 || !seen["job_0"] || !seen["job_2"] || !seen["job_4"] || seen["job_1"] || seen["job_3"] {
		t.Errorf("eligible membership = %v, complete = %v", seen, complete)
	}
	summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, appwire.SessionActivityReadParams{Ref: params.Ref})
	if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 3 || summary.Jobs.Active != 3 {
		t.Errorf("counts disagree: %+v, error %v", summary.Jobs, err)
	}
}

// TestSessionActivityJobsDescriptionSurvivesRefresh pins the sidebar's
// reported description loss: the sidebar's merged snapshot replaces a row
// wholesale when a refresh read returns it (sessionActivityStore mergeRows),
// so a refresh read must carry the same launch description the initial read
// carried. Both reads here run while the job is live, so both take the
// running-record projection override the sidebar's refresh takes.
func TestSessionActivityJobsDescriptionSurvivesRefresh(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
		StateDir: t.TempDir(), AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	executor := newDelayedExitStreamingExecutor()
	t.Cleanup(func() {
		close(executor.release)
		waitForAllJobsSettled(t, s.jobManager)
	})
	request := shelltool.Request{Command: "printf running", Description: "hold the door", Background: true}
	result := runShell(t.Context(), s.jobManager, executor, request)
	if result.JobID == "" || !result.RunningInBackground {
		t.Fatalf("background start = %+v", result)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())}
	for read := 1; read <= 2; read++ {
		page, err := s.ListActivityJobs(t.Context(), params)
		if err != nil {
			t.Fatalf("read %d: %v", read, err)
		}
		if len(page.Jobs) != 1 {
			t.Fatalf("read %d: got %d jobs, want one", read, len(page.Jobs))
		}
		job := page.Jobs[0]
		if job.JobID != result.JobID || job.OwnerSessionID != s.ID() || job.Command != request.Command || job.Description != request.Description {
			t.Fatalf("read %d: launch facts changed: %+v", read, job)
		}
		if job.Status != string(jobstore.StatusRunning) || job.Terminal || !job.HasOutput || job.OutputBytes != int64(len("running")) {
			t.Fatalf("read %d: missing live output: %+v", read, job)
		}
	}
}

func TestSessionActivityBackgroundExcludedGapHasBoundedContinuation(t *testing.T) {
	t.Parallel()
	stateDir, id := t.TempDir(), "excludedgap"
	savePastActivityMeta(t, stateDir, id, "Root")
	if err := os.MkdirAll(jobsDir(stateDir, id), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.Open(filepath.Join(jobsDir(stateDir, id), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const count = activityMaxWorkUnits + 5
	events := make([]jobstore.Event, count)
	for i := range events {
		at := time.Unix(int64(i+1), 0).UTC()
		events[i] = jobstore.Event{Kind: jobstore.EventJobStarted, JobID: fmt.Sprintf("job_gap_%04d", i), Type: jobstore.JobShell,
			OwnerSessionID: id, StartedAt: &at, Background: i == 0 || i == count-1}
	}
	if err := store.AppendBatch(events); err != nil {
		t.Fatal(err)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id), Limit: 2}
	seen := make(map[string]bool)
	complete, yielded := false, false
	for range 20 {
		page, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Jobs {
			if !row.Background || seen[row.JobID] {
				t.Fatalf("excluded or duplicate row: %+v", row)
			}
			seen[row.JobID] = true
		}
		if page.Page.Complete {
			complete = true
			break
		}
		yielded = yielded || len(page.Jobs) == 0
		if page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor {
			t.Fatalf("bounded gap did not advance: %+v", page.Page)
		}
		params.Cursor = page.Page.NextCursor
	}
	if !complete || !yielded || len(seen) != 2 || !seen["job_gap_0000"] || !seen[fmt.Sprintf("job_gap_%04d", count-1)] {
		t.Fatalf("gap lost membership/progress: seen %v, complete %v, yielded %v", seen, complete, yielded)
	}
	summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, appwire.SessionActivityReadParams{Ref: params.Ref})
	if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 2 || summary.Jobs.Active != 2 {
		t.Fatalf("gap counts disagree: %+v, error %v", summary.Jobs, err)
	}
}

func TestSessionActivityLegacyForegroundDataRemainReadable(t *testing.T) {
	t.Parallel()
	stateDir, id := t.TempDir(), identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(id)
	savePastActivityMeta(t, stateDir, id, "Root")
	outputPath := filepath.Join(jobsDir(stateDir, id), "jobs", jobID+".log")
	const output = "retained foreground evidence\nline two\n"
	jobtest.Seed(t, stateDir, id, jobID, outputPath, output, true)
	journalPath := filepath.Join(jobsDir(stateDir, id), "jobs.jsonl")
	before := make(map[string][]byte)
	for _, path := range []string{journalPath, outputPath} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = append([]byte(nil), data...)
	}
	page, err := LoadSessionActivityJobs(t.Context(), stateDir, id, appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id)})
	if err != nil || len(page.Jobs) != 0 || !page.Page.Complete {
		t.Errorf("unmarked foreground leaked into activity: %+v, error %v", page, err)
	}
	summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id)})
	if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 0 {
		t.Errorf("unmarked foreground leaked into counts: %+v, error %v", summary.Jobs, err)
	}
	tree, err := LoadSessionJobActivityTree(t.Context(), stateDir, id, appwire.JobsListParams{Ref: bucketref.RefFor("", id)})
	if err != nil || len(tree.Root.Entries) != 1 || tree.Root.Entries[0].Job == nil || tree.Root.Entries[0].Job.JobID != jobID {
		t.Fatalf("diagnostics lost foreground record: %+v, error %v", tree, err)
	}
	tail, found, err := LoadSessionJobOutputPage(stateDir, id, jobID, nil, 1024, nil)
	if err != nil || !found || tail.Data != output {
		t.Fatalf("direct output = %+v, found %v, error %v", tail, found, err)
	}
	var envelope transcriptview.MarkdownEnvelope
	readBoundTranscript(t, &transcripttool.Sources{StateDir: stateDir, JobOutputBytes: job.MaxOutputRetentionBytes}, map[string]any{"transcript_ref": "job:" + jobID, "format": "markdown"}, &envelope)
	if !strings.Contains(envelope.Content, "```text\n"+output+"```") {
		t.Fatalf("transcript lost exact output bytes: %q", envelope.Content)
	}
	for path, original := range before {
		current, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(current, original) {
			t.Fatalf("read changed retained file %s: error %v", path, err)
		}
	}
}

func TestSessionActivityRealForegroundProducersStayDiagnosticOnly(t *testing.T) {
	t.Parallel()
	for _, runtimeLimit := range []bool{false, true} {
		t.Run(fmt.Sprintf("runtime_limit_%t", runtimeLimit), func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
				StateDir: t.TempDir(), AgentsDocPath: filepath.Join(t.TempDir(), "no-AGENTS.md"),
				testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}))
			jm := s.jobManager
			se := s.env.(execenv.StreamingExecutor)
			args := shelltool.Request{Command: "printf actual-foreground-output", BlockTimeoutMS: 5000}
			var result shelltool.Result
			if runtimeLimit {
				clk := agenttest.NewFakeClock()
				jm.clock = clk
				args.Command = "printf actual-foreground-output; touch ready; sleep 30"
				args.MaxRuntimeMS = 500
				results := make(chan shelltool.Result, 1)
				go func() { results <- runShell(t.Context(), jm, se, args) }()
				clk.BlockUntil(2)
				awaitShellReady(t, se)
				clk.Advance(500 * time.Millisecond)
				result = receiveShellResult(t, results)
				if result.Status != string(jobstore.StatusStopped) || result.Reason != "run_timeout" {
					t.Fatalf("runtime outcome: %+v", result)
				}
			} else {
				result = runShell(t.Context(), jm, se, args)
				if result.Status != string(jobstore.StatusCompleted) || result.Settle == nil {
					t.Fatalf("inline outcome: %+v", result)
				}
				result.JobID = result.Settle(true)
			}
			if result.JobID == "" || result.RunningInBackground {
				t.Fatalf("foreground producer: %+v", result)
			}
			params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())}
			page, err := s.ListActivityJobs(t.Context(), params)
			if err != nil || len(page.Jobs) != 0 || !page.Page.Complete {
				t.Errorf("actual foreground leaked into activity: %+v, error %v", page, err)
			}
			summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref})
			if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 0 {
				t.Errorf("actual foreground leaked into counts: %+v, error %v", summary.Jobs, err)
			}
			if records := jm.listing().List(jobview.Filter{}); len(records) != 1 || records[0].JobID != result.JobID {
				t.Fatalf("diagnostics lost foreground handle: %+v", records)
			}
			tail, found, err := s.JobOutputPage(result.JobID, nil, 1024)
			if err != nil || !found || tail.Data != "actual-foreground-output" {
				t.Fatalf("actual foreground output: %+v, found %v, error %v", tail, found, err)
			}
		})
	}
}

func TestSessionActivitySubtreeJobsPreserveEqualKeysAcrossOwners(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md")}))
	at := time.Unix(100, 0).UTC()
	owners := make(map[string]bool)
	for i := range 2 {
		id := fmt.Sprintf("dlg_equal_owner_%d", i)
		ownerID, store := newSessionActivityChildJournal(t, s, id, at)
		if err := store.AppendBatch([]jobstore.Event{
			{Kind: jobstore.EventJobStarted, JobID: "job_unmarked_before", Type: jobstore.JobShell, OwnerSessionID: ownerID, TS: at, StartedAt: &at},
			{Kind: jobstore.EventJobStarted, JobID: "job_equal", Type: jobstore.JobShell, Background: true, OwnerSessionID: ownerID, TS: at, StartedAt: &at, Command: fmt.Sprintf("owner-%d", i)},
			{Kind: jobstore.EventJobStarted, JobID: "job_unmarked_after", Type: jobstore.JobShell, OwnerSessionID: ownerID, TS: at, StartedAt: &at},
		}); err != nil {
			t.Fatal(err)
		}
		owner := bucketref.RefFor("", ownerID)
		owners[owner] = true
		direct, err := s.ListActivityJobs(t.Context(), appwire.SessionActivityListParams{Ref: owner})
		if err != nil || len(direct.Jobs) != 1 || direct.Jobs[0].OwnerRef != owner || direct.Jobs[0].JobID != "job_equal" {
			t.Fatalf("direct owner %s: jobs=%+v error=%v", owner, direct.Jobs, err)
		}
		summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: owner})
		if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 1 || summary.Jobs.Active != 1 {
			t.Fatalf("direct counts include excluded jobs or siblings: counts=%+v error=%v", summary.Jobs, err)
		}
	}
	ref := bucketref.RefFor("", s.ID())
	direct, err := s.ListActivityJobs(t.Context(), appwire.SessionActivityListParams{Ref: ref})
	if err != nil || len(direct.Jobs) != 0 || !direct.Page.Complete {
		t.Fatalf("root direct scope includes child jobs: %+v error=%v", direct, err)
	}
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			params := appwire.SessionActivityListParams{Ref: ref, Scope: appwire.SessionActivityScopeSubtree, Limit: limit}
			seen := make(map[string]bool)
			complete := false
			for range 3 {
				page, err := s.ListActivityJobs(t.Context(), params)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range page.Jobs {
					if !owners[row.OwnerRef] || row.JobID != "job_equal" || seen[row.OwnerRef] {
						t.Fatalf("lost or duplicated source-qualified identity: %+v", row)
					}
					seen[row.OwnerRef] = true
				}
				if page.Page.Complete {
					complete = true
					break
				}
				if page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor {
					t.Fatalf("continuation did not advance: %+v", page.Page)
				}
				params.Cursor = page.Page.NextCursor
			}
			if !complete || len(seen) != len(owners) {
				t.Fatalf("subtree lost source-owned jobs: owners=%v complete=%v", seen, complete)
			}
		})
	}
	summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: ref, Scope: appwire.SessionActivityScopeSubtree})
	if err != nil || !summary.Jobs.Known || summary.Jobs.Total != len(owners) {
		t.Fatalf("subtree summary disagrees with rows: counts=%+v error=%v", summary.Jobs, err)
	}
}

type forwardedJobRow struct{ JobID, OwnerSessionID, OwnerRef string }

// forwardedJobRows walks every page and reports a row served twice.
func forwardedJobRows(t *testing.T, list func(appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error), params appwire.SessionActivityListParams) map[forwardedJobRow]bool {
	t.Helper()
	rows := make(map[forwardedJobRow]bool)
	for range 20 {
		page, err := list(params)
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range page.Jobs {
			row := forwardedJobRow{job.JobID, job.OwnerSessionID, job.OwnerRef}
			if rows[row] {
				t.Errorf("row served twice: %+v", row)
			}
			rows[row] = true
		}
		if page.Page.NextCursor == "" {
			return rows
		}
		params.Cursor = page.Page.NextCursor
	}
	t.Fatal("pages did not end")
	return nil
}

func TestSessionActivityForwardedJobsBelongToTheirOwner(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// damage changes the child's journal before the first read.
		damage func(path string) error
		// copyServes: the forwarded copy is the only evidence of the child's job.
		copyServes bool
		// partial: the subtree holds a source nobody can count.
		partial bool
	}{
		{name: "child journal read", damage: func(string) error { return nil }},
		{name: "child journal missing", damage: os.Remove, copyServes: true},
		{name: "child journal without the job", damage: func(path string) error { return os.Truncate(path, 0) }, copyServes: true},
		{name: "child journal unreadable", damage: func(path string) error { return os.WriteFile(path, []byte("{invalid}\n"), 0o600) }, copyServes: true, partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md")}))
			at := time.Unix(100, 0).UTC()
			child, store := newSessionActivityChildJournal(t, s, "dlg_forwarding", at)
			start := func(id, owner string) jobstore.Event {
				return jobstore.Event{Kind: jobstore.EventJobStarted, JobID: id, Type: jobstore.JobShell, Background: true, OwnerSessionID: owner, TS: at, StartedAt: &at}
			}
			if err := s.jobManager.store.AppendBatch([]jobstore.Event{start("job_parent", s.ID()), start("job_ownerless", "")}); err != nil {
				t.Fatal(err)
			}
			if err := store.Append(start("job_child", child)); err != nil {
				t.Fatal(err)
			}
			if err := s.jobManager.forwardEvent(start("job_child", child)); err != nil {
				t.Fatal(err)
			}
			if err := tc.damage(filepath.Join(jobsDir(s.stateDir, child), "jobs.jsonl")); err != nil {
				t.Fatal(err)
			}

			savePastActivityMetaWithTreeRevision(t, s.stateDir, child, "Child", s.ID(), 0)

			rootRef, childRef := bucketref.RefFor("", s.ID()), bucketref.RefFor("", child)
			own := map[forwardedJobRow]bool{
				{"job_parent", s.ID(), rootRef}:    true,
				{"job_ownerless", s.ID(), rootRef}: true,
			}
			// A surviving copy is readable only through the session that holds it.
			childRow := forwardedJobRow{"job_child", child, childRef}
			if tc.copyServes {
				childRow.OwnerRef = rootRef
			}
			check := func(t *testing.T, list func(appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error), summary func(appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error)) {
				t.Helper()
				for _, scope := range []appwire.SessionActivityScope{appwire.SessionActivityScopeSession, appwire.SessionActivityScopeSubtree} {
					want := map[forwardedJobRow]bool{}
					for row := range own {
						want[row] = true
					}
					if scope == appwire.SessionActivityScopeSubtree {
						want[childRow] = true
					}
					for _, limit := range []int{1, 50} {
						got := forwardedJobRows(t, list, appwire.SessionActivityListParams{Ref: rootRef, Scope: scope, Limit: limit})
						if len(got) != len(want) {
							t.Errorf("%s limit %d: rows = %v, want %v", scope, limit, got, want)
						}
						for row := range want {
							if !got[row] {
								t.Errorf("%s limit %d: missing %+v in %v", scope, limit, row, got)
							}
						}
					}
					result, err := summary(appwire.SessionActivityReadParams{Ref: rootRef, Scope: scope})
					if err != nil {
						t.Fatal(err)
					}
					if known := scope == appwire.SessionActivityScopeSession || !tc.partial; result.Jobs.Known != known {
						t.Errorf("%s: counts known = %v, want %v", scope, result.Jobs.Known, known)
					} else if known && (result.Jobs.Total != len(want) || result.Jobs.Active != len(want)) {
						t.Errorf("%s: counts = %+v, want %d running", scope, result.Jobs, len(want))
					}
					if tc.copyServes {
						continue
					}
					// The child's own list serves the very row its parent's subtree does.
					got := forwardedJobRows(t, list, appwire.SessionActivityListParams{Ref: childRef, Scope: scope, Limit: 50})
					if len(got) != 1 || !got[childRow] {
						t.Errorf("%s: child's own rows = %v, want only %+v", scope, got, childRow)
					}
				}
			}
			check(t,
				func(p appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
					return s.ListActivityJobs(t.Context(), p)
				},
				func(p appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
					return s.ActivitySummary(t.Context(), p)
				})

			dropSessionActivityIndexCache(s.stateDir, s.ID())
			check(t,
				func(p appwire.SessionActivityListParams) (appwire.SessionJobsResponse, error) {
					ref, err := appwire.ParseRef(p.Ref)
					if err != nil {
						t.Fatal(err)
					}
					return LoadSessionActivityJobs(t.Context(), s.stateDir, ref.ThreadID, p)
				},
				func(p appwire.SessionActivityReadParams) (appwire.SessionActivitySummary, error) {
					return LoadSessionActivitySummary(t.Context(), s.stateDir, s.ID(), p)
				})

			// A row's ref must resolve the row's own job on the saved read.
			ref, err := appwire.ParseRef(childRow.OwnerRef)
			if err != nil {
				t.Fatal(err)
			}
			job, found, err := LoadSessionJobGet(s.stateDir, ref.ThreadID, childRow.JobID, nil)
			if !tc.partial && (err != nil || !found || job.OwnerSessionID != child || job.OwnerRef != childRow.OwnerRef) {
				t.Errorf("single read = %+v found=%v error=%v, want %+v", job, found, err, childRow)
			}
		})
	}
}

func TestSessionActivityWatchesPreserveEqualKeysAcrossReceivers(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md")}))
	at := time.Unix(100, 0).UTC()
	receivers := make(map[string]bool)
	for i := range 2 {
		ownerID, store := newSessionActivityChildJournal(t, s, fmt.Sprintf("dlg_watch_owner_%d", i), at)
		if err := store.Append(jobstore.Event{Kind: jobstore.EventWatchRegistered, WatchID: "watch_equal", TS: at, Watch: &jobstore.WatchEvent{
			Generation: "g", OwnerSessionID: ownerID, VisibleSessionID: ownerID, Target: "self", ConfigHash: "hash",
			Config: &jobstore.WatchConfigSnapshot{
				Target: "self", ReceiverSessionID: ownerID, Note: "event watch",
				Events: []string{"assistant.tool"}, Every: 2,
				EventFilter: &jobstore.WatchEventFilterSnapshot{ToolName: "shell", Status: "ok"},
			},
		}}); err != nil {
			t.Fatal(err)
		}
		receivers[bucketref.RefFor("", ownerID)] = true
	}
	for receiver := range receivers {
		direct, err := s.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: receiver})
		if err != nil || len(direct.Watches) != 1 || direct.Watches[0].ReceiverRef != receiver || direct.Watches[0].Watch.ID != "watch_equal" {
			t.Errorf("selected receiver %s lost its own watch: rows=%+v error=%v", receiver, direct.Watches, err)
		}
		if err == nil && len(direct.Watches) == 1 {
			watch := direct.Watches[0].Watch
			if watch.Note != "event watch" || watch.WildcardEvents || len(watch.Events) != 1 || watch.Events[0] != "assistant.tool" ||
				len(watch.Cadence) != 1 || watch.Cadence[0].Kind != "events" || watch.Cadence[0].Every != 2 ||
				watch.Cadence[0].Filter != "tool_name=shell, status=ok" || watch.Active || watch.CreatedAt == "" {
				t.Errorf("selected receiver %s lost retained watch condition: watch=%+v", receiver, watch)
			}
		}
	}
	ref := bucketref.RefFor("", s.ID())
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprintf("limit_%d", limit), func(t *testing.T) {
			params := appwire.SessionActivityListParams{Ref: ref, Scope: appwire.SessionActivityScopeSubtree, Limit: limit}
			seen := make(map[string]bool)
			complete := false
			for range 3 {
				page, err := s.ListActivityWatches(t.Context(), params)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range page.Watches {
					if !receivers[row.ReceiverRef] || row.OwnerRef != row.ReceiverRef || row.Watch.ID != "watch_equal" || seen[row.ReceiverRef] {
						t.Fatalf("lost or duplicated receiver-qualified identity: %+v", row)
					}
					seen[row.ReceiverRef] = true
				}
				if page.Page.Complete {
					complete = true
					break
				}
				if page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor {
					t.Fatalf("continuation did not advance: %+v", page.Page)
				}
				params.Cursor = page.Page.NextCursor
			}
			if !complete || len(seen) != len(receivers) {
				t.Fatalf("subtree lost receiver-owned watches: receivers=%v complete=%v", seen, complete)
			}
		})
	}
	summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: ref, Scope: appwire.SessionActivityScopeSubtree})
	if err != nil || summary.Watches.Total != len(receivers) || summary.Watches.Known {
		t.Fatalf("subtree lost registrations or claimed known armed state: counts=%+v error=%v", summary.Watches, err)
	}
}

func TestSessionActivityWatchSourceRemainsPhysicalWithParentReceiver(t *testing.T) {
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md")}))
	at := time.Unix(100, 0).UTC()
	sourceID, store := newSessionActivityChildJournal(t, s, "dlg_watch_source", at)
	if err := store.Append(jobstore.Event{Kind: jobstore.EventWatchRegistered, WatchID: "watch_source", TS: at, Watch: &jobstore.WatchEvent{
		Generation: "g", OwnerSessionID: sourceID, VisibleSessionID: s.ID(), Target: "job_equal", ConfigHash: "hash",
		Config: &jobstore.WatchConfigSnapshot{
			Target: "job_equal", ReceiverSessionID: s.ID(), OutputMatch: "ready",
			ProgressIntervalMS: 45000, Note: "deploy gate",
		},
	}}); err != nil {
		t.Fatal(err)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID())}
	live, err := s.ListActivityWatches(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	// A retained reader must recover source authority from the journal itself.
	dropSessionActivityIndexCache(s.stateDir, s.ID())
	retained, err := LoadSessionActivityWatches(t.Context(), s.stateDir, s.ID(), params)
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range []appwire.SessionWatchesResponse{live, retained} {
		if len(page.Watches) != 1 {
			t.Fatalf("watch rows = %+v", page)
		}
		row := page.Watches[0]
		encoded, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		var source string
		if err := json.Unmarshal(fields["sourceRef"], &source); err != nil {
			t.Fatalf("missing physical source reference: %v", err)
		}
		if source != bucketref.RefFor("", sourceID) || row.OwnerRef != params.Ref || row.ReceiverRef != params.Ref || row.Watch.Target != "job_equal" {
			t.Fatalf("source/receiver authority lost: source=%s row=%+v", source, row)
		}
		watch := row.Watch
		if watch.OutputMatch != "ready" || watch.Note != "deploy gate" || len(watch.Cadence) != 2 ||
			watch.Cadence[0].Kind != "output" || watch.Cadence[1].Kind != "progress" ||
			watch.Cadence[1].Seconds != 45 || watch.Cadence[1].DerivedNextFireAt != "" ||
			watch.Active || watch.CreatedAt == "" {
			t.Fatalf("retained condition lost: watch=%+v", watch)
		}
	}
}

func TestSessionActivityRoutedWatchPreservesPhysicalSource(t *testing.T) {
	fixture := newStableWatchRuntimeFixture(t, nil)
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", fixture.root.ID())}
	live, err := fixture.root.ListActivityWatches(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if len(live.Watches) != 1 {
		t.Fatalf("routed watch missing: %+v", live)
	}
	row := live.Watches[0]
	if row.SourceRef != bucketref.RefFor("", fixture.source.ID()) || row.ReceiverRef != params.Ref || row.OwnerRef != params.Ref {
		t.Fatalf("routed watch authority lost: %+v", row)
	}
}

func TestSessionActivityWatchReceiverOwnership(t *testing.T) {
	t.Parallel()
	fixture := newStableWatchRuntimeBase(t, nil)
	fixture.bindWatchActivity(64)
	args := watch.Request{Source: "dlg_source", Target: watch.Caller, Events: []string{"communicate"}, ReceiverSessionID: fixture.root.ID(), ReceiverNotify: func(delivery.JobNotification) {}}
	result, err := fixture.sourceJM.configureWatch(args)
	if err != nil {
		t.Fatal(err)
	}
	requireSessionActivityInvalidation(t, fixture.source.Events(), fixture.root.ID(), fixture.root.ID(), appwire.SessionActivityResourceWatches)
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", fixture.root.ID())}
	page, err := fixture.root.ListActivityWatches(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Watches) != 1 || page.Watches[0].Watch.ID != result.WatchID || page.Watches[0].State != appwire.SessionWatchStateArmed || page.Watches[0].ReceiverRef != params.Ref || page.Watches[0].OwnerRef != params.Ref || page.Watches[0].SourceRef != bucketref.RefFor("", fixture.source.ID()) {
		t.Fatalf("receiver row=%+v", page)
	}
	childPage, err := fixture.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", fixture.source.ID())})
	if err != nil {
		t.Fatal(err)
	}
	if len(childPage.Watches) != 0 || !childPage.Page.Complete {
		t.Fatalf("source inherited receiver watch: %+v", childPage)
	}
	onSessionEventKD(fixture.sourceJM, events.EventCommunicate, events.CommunicateData{Message: "delivery"})
	requireSessionActivityInvalidation(t, fixture.source.Events(), fixture.root.ID(), fixture.root.ID(), appwire.SessionActivityResourceWatches)
	page, err = fixture.root.ListActivityWatches(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if page.Watches[0].Watch.Deliveries != 1 {
		t.Fatalf("delivery count=%+v", page)
	}
	if _, err = fixture.sourceJM.clearReceiverWatchByID(result.WatchID, fixture.root.ID(), ""); err != nil {
		t.Fatal(err)
	}
	requireSessionActivityInvalidation(t, fixture.source.Events(), fixture.root.ID(), fixture.root.ID(), appwire.SessionActivityResourceWatches)
	page, err = fixture.root.ListActivityWatches(t.Context(), params)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Watches) != 1 || page.Watches[0].State != appwire.SessionWatchStateEnded || page.Watches[0].Watch.EndReason == "" || page.Watches[0].Watch.Deliveries != 1 {
		t.Fatalf("end lost: %+v", page)
	}
}

func TestSessionActivityDurableWatchClearInvalidatesReceiver(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name     string
		rejected bool
		own      bool
	}{{name: "receiver"}, {name: "rejected", rejected: true}, {name: "empty-receiver", own: true}} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			fixture := newStableWatchRuntimeBase(t, nil)
			fixture.bindWatchActivity(64)
			target := fixture.root.ID()
			args := watch.Request{Source: "dlg_source", Target: watch.Caller, Events: []string{"communicate"}, ReceiverSessionID: target, ReceiverNotify: func(delivery.JobNotification) {}}
			if scenario.own {
				target = fixture.source.ID()
				args.ReceiverSessionID = ""
				args.ReceiverNotify = nil
			}
			result, err := fixture.sourceJM.configureWatch(args)
			if err != nil {
				t.Fatal(err)
			}
			requireSessionActivityInvalidation(t, fixture.source.Events(), target, target, appwire.SessionActivityResourceWatches)
			fixture.sourceJM.mu.Lock()
			for key, cfg := range fixture.sourceJM.watches.All() {
				if cfg.watchID == result.WatchID {
					closeWatchConfig(cfg)
					fixture.sourceJM.watches.Remove(key)
				}
			}
			fixture.sourceJM.mu.Unlock()
			if scenario.rejected {
				appendEvents := fixture.sourceJM.appendEvents
				t.Cleanup(func() { fixture.sourceJM.appendEvents = appendEvents })
				fixture.sourceJM.appendEvents = func([]jobstore.Event) error { return os.ErrPermission }
			}
			_, err = fixture.sourceJM.clearWatchByID(result.WatchID)
			if !scenario.rejected {
				if err != nil {
					t.Fatal(err)
				}
				requireSessionActivityInvalidation(t, fixture.source.Events(), target, target, appwire.SessionActivityResourceWatches)
				return
			}
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("rejected clear=%v", err)
			}
			select {
			case event := <-fixture.source.Events():
				t.Fatalf("rejected clear emitted mutation: %+v", event)
			default:
			}
			watches, err := fixture.sourceJM.store.LoadWatches()
			if err != nil || watches[result.WatchID] == nil || !watches[result.WatchID].Active {
				t.Fatalf("rejected clear changed authority: watches=%+v err=%v", watches, err)
			}
		})
	}
}

// releasedWatchFixture is a root session with one settled, still resident
// delegate, and a subscriber that rereads the root's watch counts on every
// watches invalidation addressed to the root.
type releasedWatchFixture struct {
	root       *Session
	delegateID string
	runtime    *Session
	reads      chan appwire.SessionActivityCounts
	// consumed closes once the root's stream has ended and been read out.
	consumed chan struct{}
}

func newReleasedWatchFixture(t *testing.T, isolation string, watched bool) *releasedWatchFixture {
	t.Helper()
	workspace := t.TempDir()
	if isolation != "" {
		copyWorktreeBaseRepo(t, workspace)
	}
	// The delegate's turn waits for the watch, which only a running source takes,
	// and then fires it: a restore announces only the end of a silent watch.
	watchPlaced := make(chan struct{})
	placed := sync.OnceFunc(func() { close(watchPlaced) })
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		<-watchPlaced
		return agenttest.CommunicateResponse(true, "done")
	}))
	f := &releasedWatchFixture{reads: make(chan appwire.SessionActivityCounts, 64), consumed: make(chan struct{})}
	root, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		clock:            agenttest.NewFakeClock(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.root = root
	root.SetDescendantEventFunc(f.observe)
	go func() {
		defer close(f.consumed)
		for event := range root.Events() {
			f.observe(event)
		}
	}()
	t.Cleanup(func() {
		placed()
		root.Close()
		<-f.consumed
	})

	result := root.createDelegate(t.Context(), delegateArgs{Task: "hold a watch", Isolation: isolation})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	f.delegateID = result.DelegateID
	if watched {
		f.watchDelegate(t)
	}
	placed()
	sub := root.subagents.get(result.ChildSessionID)
	sub.mu.Lock()
	done := sub.done
	sub.mu.Unlock()
	select {
	case <-done:
	case <-time.After(idleReleaseFirstGenerationTripwire):
		t.Fatal("delegate runner did not finish")
	}
	f.runtime = sub.sess
	testwait.Until(t, "the delivered watch frame to settle", f.runtime.idleReleasePregatesClear)
	return f
}

func (f *releasedWatchFixture) observe(event events.SessionEvent) {
	change, ok := event.Data.(events.SessionActivityChangedData)
	if !ok || change.ThreadID != f.root.ID() || !slices.Contains(change.Resources, appwire.SessionActivityResourceWatches) {
		return
	}
	summary, err := f.root.ActivitySummary(context.Background(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", f.root.ID())})
	if err == nil {
		f.reads <- summary.Watches
	}
}

func (f *releasedWatchFixture) watchDelegate(t *testing.T) {
	t.Helper()
	if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
		"operation": "create", "source": f.delegateID, "events": []any{"communicate"},
	}, 4096); err != nil {
		t.Fatal(err)
	}
	// The list establishes the sources, as opening the Watches view does.
	if state := f.onlyWatchState(t); state != appwire.SessionWatchStateArmed {
		t.Fatalf("watch state before the release = %q", state)
	}
	f.requireFreshCounts(t, appwire.SessionActivityCounts{Known: true, Total: 1, Active: 1})
}

func (f *releasedWatchFixture) onlyWatchState(t *testing.T) appwire.SessionWatchState {
	t.Helper()
	page, err := f.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: bucketref.RefFor("", f.root.ID())})
	if err != nil || !page.Page.Complete || len(page.Watches) != 1 {
		t.Fatalf("watches=%+v error=%v", page, err)
	}
	return page.Watches[0].State
}

// awaitCounts waits until the subscriber's latest read is want, then checks that
// a read made now, as a client opening the session makes it, agrees.
func (f *releasedWatchFixture) awaitCounts(t *testing.T, want appwire.SessionActivityCounts) {
	t.Helper()
	var last appwire.SessionActivityCounts
	for last != want {
		select {
		case last = <-f.reads:
		case <-time.After(idleReleaseFirstGenerationTripwire):
			t.Fatalf("subscriber still shows %+v, want %+v", last, want)
		}
	}
	f.requireFreshCounts(t, want)
}

func (f *releasedWatchFixture) requireFreshCounts(t *testing.T, want appwire.SessionActivityCounts) {
	t.Helper()
	fresh, err := f.root.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", f.root.ID())})
	if err != nil || fresh.Watches != want {
		t.Fatalf("fresh read=%+v error=%v, want %+v", fresh.Watches, err, want)
	}
}

func (f *releasedWatchFixture) manageLane(t *testing.T, operation string) {
	t.Helper()
	if _, err := f.root.reg.Get("manage_worktree").Exec(t.Context(), f.root.currentEnv(), map[string]any{"operation": operation, "id": f.delegateID}); err != nil {
		t.Fatal(err)
	}
}

func TestSessionActivityWatchesFollowTheHoldersRuntime(t *testing.T) {
	t.Parallel()
	unproven := appwire.SessionActivityCounts{Total: 1}
	ended := appwire.SessionActivityCounts{Known: true, Total: 1, Completed: 1}
	for _, tt := range []struct {
		name      string
		isolation string
		release   func(*testing.T, *releasedWatchFixture)
		want      appwire.SessionActivityCounts
		state     appwire.SessionWatchState
		restores  bool
	}{
		{name: "idle", want: unproven, state: appwire.SessionWatchStateUnknown, restores: true, release: func(t *testing.T, f *releasedWatchFixture) {
			if !f.runtime.releaseIdleRuntimeAfterFinalize() {
				t.Fatal("idle release refused")
			}
		}},
		{name: "capacity", want: unproven, state: appwire.SessionWatchStateUnknown, restores: true, release: func(t *testing.T, f *releasedWatchFixture) {
			c := f.root.delegateController
			c.mu.Lock()
			c.maxRetainedTerminal = 1
			c.mu.Unlock()
			if err := f.root.reclaimDelegateRuntimeCapacity(1); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "lane unlock", isolation: "worktree", want: unproven, state: appwire.SessionWatchStateUnknown, release: func(t *testing.T, f *releasedWatchFixture) {
			f.manageLane(t, "unlock")
		}},
		{name: "lane disposal", isolation: "worktree", want: ended, state: appwire.SessionWatchStateEnded, release: func(t *testing.T, f *releasedWatchFixture) {
			f.manageLane(t, "dispose")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newReleasedWatchFixture(t, tt.isolation, true)

			tt.release(t, f)
			if f.root.delegateController.residentDelegateRuntime(f.delegateID) != nil {
				t.Fatal("release left the runtime resident")
			}
			f.awaitCounts(t, tt.want)
			if state := f.onlyWatchState(t); state != tt.state {
				t.Fatalf("watch state after the release = %q, want %q", state, tt.state)
			}
			if !tt.restores {
				return
			}

			if _, _, err := f.root.restoreColdDelegateAttentionRuntime(f.delegateID); err != nil {
				t.Fatal(err)
			}
			f.awaitCounts(t, ended)
			if state := f.onlyWatchState(t); state != appwire.SessionWatchStateEnded {
				t.Fatalf("watch state after the restore = %q", state)
			}
		})
	}
}

func TestSessionActivityReleaseWithoutWatchesSendsNoWatchesInvalidation(t *testing.T) {
	t.Parallel()
	f := newReleasedWatchFixture(t, "", false)
	if !f.runtime.releaseIdleRuntimeAfterFinalize() {
		t.Fatal("idle release refused")
	}
	if _, _, err := f.root.restoreColdDelegateAttentionRuntime(f.delegateID); err != nil {
		t.Fatal(err)
	}
	f.root.Close()
	<-f.consumed
	if got := len(f.reads); got != 0 {
		t.Fatalf("release and restore of a runtime without watches sent %d watches invalidations", got)
	}
}
