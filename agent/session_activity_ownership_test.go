package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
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
	const count = activityquery.MaxWorkUnits + 5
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

// The four prompts the subagent-drain fixture's adapter routes on. They are
// distinct so one cannot prefix another, and each appears as the assignment
// user message of exactly one session.
const (
	subagentDrainCoordinatorPrompt = "COORDINATOR_DRAIN_HOLD_TASK"
	subagentDrainWorkerOnePrompt   = "WORKER_ONE_DRAIN_HOLD_TASK"
	subagentDrainWorkerTwoPrompt   = "WORKER_TWO_DRAIN_HOLD_TASK"
	subagentDrainGrandchildPrompt  = "GRANDCHILD_DRAIN_HOLD_TASK"
)

// subagentDrainAdapter routes each session by its first user message and
// counts the calls to that session's script. It holds no mutex across a
// blocking step: the whole point of the fixture is several sessions blocked in
// Complete at once, and the shared fakeAdapter's lock would serialize them.
type subagentDrainAdapter struct {
	name string

	mu    sync.Mutex
	steps map[string]int

	coordinatorReached chan struct{}
	coordinatorRelease chan struct{}
	workerOneReached   chan struct{}
	workerOneRelease   chan struct{}
	workerTwoReached   chan struct{}
	workerTwoSpawn     chan struct{}
	workerTwoParked    chan struct{}
	workerTwoRelease   chan struct{}
	grandchildReached  chan struct{}
	grandchildRelease  chan struct{}

	coordinatorOnce   sync.Once
	workerOneOnce     sync.Once
	workerTwoOnce     sync.Once
	workerTwoParkOnce sync.Once
	grandchildOnce    sync.Once

	coordinatorReleaseOnce sync.Once
	workerOneReleaseOnce   sync.Once
	workerTwoSpawnOnce     sync.Once
	workerTwoReleaseOnce   sync.Once
	grandchildReleaseOnce  sync.Once
}

// release closes ch exactly once, so a test that releases a step in the middle
// of its script and again in cleanup cannot panic on the second close.
func closeStepOnce(once *sync.Once, ch chan struct{}) {
	once.Do(func() { close(ch) })
}

func newSubagentDrainAdapter() *subagentDrainAdapter {
	return &subagentDrainAdapter{
		name:               "openai",
		steps:              make(map[string]int),
		coordinatorReached: make(chan struct{}),
		coordinatorRelease: make(chan struct{}),
		workerOneReached:   make(chan struct{}),
		workerOneRelease:   make(chan struct{}),
		workerTwoReached:   make(chan struct{}),
		workerTwoSpawn:     make(chan struct{}),
		workerTwoParked:    make(chan struct{}),
		workerTwoRelease:   make(chan struct{}),
		grandchildReached:  make(chan struct{}),
		grandchildRelease:  make(chan struct{}),
	}
}

func (a *subagentDrainAdapter) Name() string { return a.name }

func (a *subagentDrainAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *subagentDrainAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	// The session title namer calls with no tools; answering it immediately is
	// what keeps it from consuming a scripted step.
	if len(req.Tools) == 0 {
		return agenttest.FinalResponse("title"), nil
	}
	prompt := subagentDrainPrompt(req)
	a.mu.Lock()
	a.steps[prompt]++
	step := a.steps[prompt]
	a.mu.Unlock()
	switch prompt {
	case subagentDrainCoordinatorPrompt:
		switch step {
		case 1:
			return delegateToolCall("coordinator-worker-one", map[string]any{"prompt": subagentDrainWorkerOnePrompt}), nil
		case 2:
			return delegateToolCall("coordinator-worker-two", map[string]any{"prompt": subagentDrainWorkerTwoPrompt}), nil
		default:
			a.coordinatorOnce.Do(func() { close(a.coordinatorReached) })
			<-a.coordinatorRelease
			return agenttest.FinalResponse("coordinator parked in its drain"), nil
		}
	case subagentDrainWorkerOnePrompt:
		a.workerOneOnce.Do(func() { close(a.workerOneReached) })
		<-a.workerOneRelease
		return agenttest.FinalResponse("worker one finished"), nil
	case subagentDrainWorkerTwoPrompt:
		if step == 1 {
			a.workerTwoOnce.Do(func() { close(a.workerTwoReached) })
			<-a.workerTwoSpawn
			return delegateToolCall("worker-two-grandchild", map[string]any{"prompt": subagentDrainGrandchildPrompt}), nil
		}
		a.workerTwoParkOnce.Do(func() { close(a.workerTwoParked) })
		<-a.workerTwoRelease
		return agenttest.FinalResponse("worker two finished"), nil
	case subagentDrainGrandchildPrompt:
		a.grandchildOnce.Do(func() { close(a.grandchildReached) })
		<-a.grandchildRelease
		return agenttest.FinalResponse("grandchild finished"), nil
	}
	return agenttest.FinalResponse("unscripted"), nil
}

// subagentDrainPrompt returns the assignment this session was given. Only user
// messages are searched: a session's first user message is its environment
// context, and its task follows it, while the tool-call arguments naming a
// child's prompt live in assistant messages the walk never reads.
func subagentDrainPrompt(req llm.Request) string {
	for _, message := range req.Messages {
		if message.Role != llm.RoleUser {
			continue
		}
		text := message.Text()
		for _, prompt := range []string{
			subagentDrainCoordinatorPrompt,
			subagentDrainWorkerOnePrompt,
			subagentDrainWorkerTwoPrompt,
			subagentDrainGrandchildPrompt,
		} {
			if strings.Contains(text, prompt) {
				return prompt
			}
		}
	}
	return ""
}

// A coordinator delegate that ends its turn with child delegates still running
// parks in its finalization drain for the whole wait, so its stated intent
// freezes. The row must instead report the descendants it waits on, and every
// change in that set must reach a loaded row as an ordered hold sample (#6693
// extended to subagents).
//
// The fixture drives real delegates through real tool calls: the coordinator
// starts two workers, then ends its turn while both are blocked in their
// provider calls. Nothing is synthesized, and no step completes a subagent's
// run on its own.
func TestDelegateActivityRowReportsTheSubagentsItsDrainWaitsOn(t *testing.T) {
	t.Parallel()
	adapter := newSubagentDrainAdapter()
	client := llm.NewClient()
	client.Register(adapter)
	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: t.TempDir(),
		// Depth 3 is what makes the grandchild legal, and the root's delegation
		// allowance follows it. Without the wider turn limit the two concurrent
		// worker turns are refused as start_blocked instead of running.
		MaxSubagentDepth:           3,
		MaxConcurrentDelegateTurns: 6,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	var recorder sessionEventRecorder
	stop := make(chan struct{})
	stream := parent.Events()
	go func() {
		for {
			select {
			case event, ok := <-stream:
				if !ok {
					return
				}
				recorder.record(event)
			case <-stop:
				return
			}
		}
	}()
	// Release every blocked step before Close, or the tree's shutdown spends
	// its join budget on provider calls that ignore cancellation.
	t.Cleanup(parent.Close)
	t.Cleanup(func() {
		closeStepOnce(&adapter.coordinatorReleaseOnce, adapter.coordinatorRelease)
		closeStepOnce(&adapter.workerOneReleaseOnce, adapter.workerOneRelease)
		closeStepOnce(&adapter.workerTwoSpawnOnce, adapter.workerTwoSpawn)
		closeStepOnce(&adapter.workerTwoReleaseOnce, adapter.workerTwoRelease)
		closeStepOnce(&adapter.grandchildReleaseOnce, adapter.grandchildRelease)
	})
	t.Cleanup(func() { close(stop) })

	result := parent.createDelegate(context.Background(), delegateArgs{Task: subagentDrainCoordinatorPrompt})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	coordinatorID := result.DelegateID
	waitForDelegates(t, adapter.workerOneReached, "worker one to reach its provider call")
	waitForDelegates(t, adapter.workerTwoReached, "worker two to reach its provider call")
	waitForDelegates(t, adapter.coordinatorReached, "the coordinator to park before its final response")

	// (a) Mid-turn with the same two running workers is NOT a drain hold: the
	// coordinator is still working, and the fields must not claim otherwise.
	midTurn := requireDelegateActivityRow(t, delegateActivityRows(t, parent), coordinatorID)
	if midTurn.Terminal {
		t.Fatal("the coordinator reads terminal mid-turn; the negative needs a live row")
	}
	if midTurn.DrainHeldBySubagents || midTurn.RunningSubagentCount != 0 {
		t.Fatalf("mid-turn coordinator reports subagent hold %v / count %d; a running delegate is not parked",
			midTurn.DrainHeldBySubagents, midTurn.RunningSubagentCount)
	}

	// (b) End the coordinator's turn. Its drain takes the run while both workers
	// still run, so the row and the pushed frame report the two-subagent wait.
	closeStepOnce(&adapter.coordinatorReleaseOnce, adapter.coordinatorRelease)
	testwait.Until(t, "a pushed frame carrying the two-subagent hold", func() bool {
		for _, frame := range recordedHoldFrames(&recorder, coordinatorID) {
			if frame.DrainHeldBySubagents && frame.RunningSubagentCount == 2 {
				return true
			}
		}
		return false
	})
	held := requireDelegateActivityRow(t, delegateActivityRows(t, parent), coordinatorID)
	if !held.DrainHeldBySubagents || held.RunningSubagentCount != 2 {
		t.Fatalf("read row reports subagent hold %v / count %d while the drain waits on two workers; want the hold",
			held.DrainHeldBySubagents, held.RunningSubagentCount)
	}
	heldFrame := lastFrameMatching(recordedHoldFrames(&recorder, coordinatorID), func(frame events.DelegateUpdatedData) bool {
		return frame.DrainHeldBySubagents && frame.RunningSubagentCount == 2
	})
	if heldFrame.HoldSequence == 0 {
		t.Fatal("the held frame carries no hold sequence; a client would have no order to apply")
	}
	if held.HoldSequence != heldFrame.HoldSequence {
		t.Fatalf("read row holdSequence = %d while the frame said %d; the two carriers disagree about the same sample",
			held.HoldSequence, heldFrame.HoldSequence)
	}

	// (c) One worker finishing drops the count without moving drainHeld, so the
	// finishing descendant's own publication must carry the coordinator's
	// updated sample.
	closeStepOnce(&adapter.workerOneReleaseOnce, adapter.workerOneRelease)
	testwait.Until(t, "a frame reporting the coordinator's one-subagent hold", func() bool {
		for _, frame := range recordedHoldFrames(&recorder, coordinatorID) {
			if frame.DrainHeldBySubagents && frame.RunningSubagentCount == 1 && frame.HoldSequence > heldFrame.HoldSequence {
				return true
			}
		}
		return false
	})
	one := lastFrameMatching(recordedHoldFrames(&recorder, coordinatorID), func(frame events.DelegateUpdatedData) bool {
		return frame.DrainHeldBySubagents && frame.RunningSubagentCount == 1
	})
	oneRow := requireDelegateActivityRow(t, delegateActivityRows(t, parent), coordinatorID)
	if !oneRow.DrainHeldBySubagents || oneRow.RunningSubagentCount != 1 || oneRow.HoldSequence != one.HoldSequence {
		t.Fatalf("after one worker finished: read row hold %v / count %d / sequence %d; want the one-subagent hold at the frame's sequence %d",
			oneRow.DrainHeldBySubagents, oneRow.RunningSubagentCount, oneRow.HoldSequence, one.HoldSequence)
	}

	// (d) A grandchild starting under the parked coordinator is a new descendant
	// in its drain. The coordinator publishes nothing itself, so the
	// descendant's update must also carry its ancestor's bumped sample.
	closeStepOnce(&adapter.workerTwoSpawnOnce, adapter.workerTwoSpawn)
	waitForDelegates(t, adapter.grandchildReached, "the grandchild to reach its provider call")
	testwait.Until(t, "a frame reporting the coordinator's two-subagent hold again", func() bool {
		for _, frame := range recordedHoldFrames(&recorder, coordinatorID) {
			if frame.DrainHeldBySubagents && frame.RunningSubagentCount == 2 && frame.HoldSequence > one.HoldSequence {
				return true
			}
		}
		return false
	})
	two := lastFrameMatching(recordedHoldFrames(&recorder, coordinatorID), func(frame events.DelegateUpdatedData) bool {
		return frame.DrainHeldBySubagents && frame.RunningSubagentCount == 2 && frame.HoldSequence > one.HoldSequence
	})
	twoRow := requireDelegateActivityRow(t, delegateActivityRows(t, parent), coordinatorID)
	if !twoRow.DrainHeldBySubagents || twoRow.RunningSubagentCount != 2 || twoRow.HoldSequence != two.HoldSequence {
		t.Fatalf("after the grandchild started: read row hold %v / count %d / sequence %d; want the two-subagent hold at the frame's sequence %d",
			twoRow.DrainHeldBySubagents, twoRow.RunningSubagentCount, twoRow.HoldSequence, two.HoldSequence)
	}

	// (e) The remaining descendants finish, ending the drain. The settled row and
	// the clearing frame both stop claiming the wait, and the clearing sample is
	// ordered after the last held one.
	closeStepOnce(&adapter.grandchildReleaseOnce, adapter.grandchildRelease)
	closeStepOnce(&adapter.workerTwoReleaseOnce, adapter.workerTwoRelease)
	var settled appwire.SessionDelegate
	testwait.Until(t, "the coordinator's row to settle with no subagent hold", func() bool {
		settled = requireDelegateActivityRow(t, delegateActivityRows(t, parent), coordinatorID)
		return settled.Terminal && !settled.DrainHeldBySubagents && settled.RunningSubagentCount == 0
	})
	testwait.Until(t, "a clearing frame for the coordinator ordered after the last held sample", func() bool {
		for _, frame := range recordedHoldFrames(&recorder, coordinatorID) {
			if !frame.DrainHeldBySubagents && frame.RunningSubagentCount == 0 && frame.HoldSequence > two.HoldSequence {
				return true
			}
		}
		return false
	})
	if !settled.Terminal {
		t.Fatal("the coordinator's row never settled after its descendants finished")
	}
}

// lastFrameMatching returns the newest matching frame, or the zero value when
// none matched. Callers have already waited for one to exist.
func lastFrameMatching(frames []events.DelegateUpdatedData, match func(events.DelegateUpdatedData) bool) events.DelegateUpdatedData {
	var found events.DelegateUpdatedData
	for _, frame := range frames {
		if match(frame) {
			found = frame
		}
	}
	return found
}

func waitForDelegates(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func delegateActivityRows(t *testing.T, s *Session) []appwire.SessionDelegate {
	t.Helper()
	page, err := s.ListActivityDelegates(t.Context(), appwire.SessionActivityListParams{
		Ref:   bucketref.RefFor("", s.ID()),
		Scope: appwire.SessionActivityScopeSubtree,
	})
	if err != nil {
		t.Fatalf("read delegate activity: %v", err)
	}
	return page.Delegates
}

func requireDelegateActivityRow(t *testing.T, rows []appwire.SessionDelegate, delegateID string) appwire.SessionDelegate {
	t.Helper()
	for _, row := range rows {
		if row.DelegateID == delegateID {
			return row
		}
	}
	t.Fatalf("no activity row for delegate %s among %d rows", delegateID, len(rows))
	return appwire.SessionDelegate{}
}

// A delegate whose run is held open by its finalization drain because its own
// background shell is still running must say so on the row a client reads
// (#6693). Before the join, the row read exactly like a delegate mid-turn: the
// same running lifecycle, with LatestActivityAt frozen for the whole hold.
//
// The wait is not synthesized: the fixture drives a real delegate through a
// real background shell that is genuinely still running, and the assertion
// reads the same collection read the hub serves. Nothing completes the job.
func TestDelegateActivityRowReportsTheOwnedJobItsDrainWaitsOn(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)

	row := requireDelegateActivityRow(t, delegateActivityRows(t, fixture.parent), fixture.result.DelegateID)
	if row.Terminal {
		t.Fatal("the held delegate's row reads terminal; the case under test is a live row that shows no reason")
	}
	if !row.DrainHeldByJobs {
		t.Fatal("row drainHeldByJobs is unset while the drain holds the run open; nothing on the row says why the delegate is still running")
	}
	if row.RunningJobCount != 1 {
		t.Fatalf("row runningJobCount = %d, want 1 while the drain holds the run open", row.RunningJobCount)
	}
	started, err := time.Parse(time.RFC3339Nano, row.OldestRunningJobStartedAt)
	if err != nil {
		t.Fatalf("row oldestRunningJobStartedAt = %q, want an RFC3339Nano start: %v", row.OldestRunningJobStartedAt, err)
	}
	if started.IsZero() {
		t.Fatal("row oldestRunningJobStartedAt is the zero time; a running job always states when it started")
	}
}

// The other direction: a delegate that is genuinely mid-turn with no job of
// its own reports no wait, so the field cannot be satisfied by always
// reporting something. The delegate is held inside its provider call, which is
// the state the old row could not distinguish from the drain hold.
func TestDelegateActivityRowWithNoRunningJobReportsNoWait(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	hold := make(chan struct{})
	var enteredOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(hold) }) }
	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			enteredOnce.Do(func() { close(entered) })
			<-hold
			return agenttest.FinalResponse("thought with no job")
		},
	}...)
	client := llm.NewClient()
	client.Register(adapter)
	root, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() {
		release()
		root.Close()
	})

	result := root.createDelegate(context.Background(), delegateArgs{Task: "think with no job"})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the delegate never reached its provider call")
	}

	row := requireDelegateActivityRow(t, delegateActivityRows(t, root), result.DelegateID)
	if row.Terminal {
		t.Fatal("the mid-turn delegate's row reads terminal; the negative needs a live row")
	}
	if row.RunningJobCount != 0 {
		t.Fatalf("row runningJobCount = %d on a delegate with no job, want the field absent", row.RunningJobCount)
	}
	if row.DrainHeldByJobs {
		t.Fatal("row drainHeldByJobs is set on a delegate with no job; the hold cannot be satisfied by always reporting one")
	}
	if row.OldestRunningJobStartedAt != "" {
		t.Fatalf("row oldestRunningJobStartedAt = %q on a delegate with no job, want it absent", row.OldestRunningJobStartedAt)
	}
}

// drainHoldFixture is a parent whose child starts a background shell and then
// parks inside its provider call, so a test can read the child's row while the
// shell is already running and the drain has not yet taken hold. It records the
// parent's own event stream: the stream a pushed delegate/updated frame reaches.
type drainHoldFixture struct {
	parent      *Session
	child       *subagent
	env         *heldJobEnvironment
	drainClock  *ownedJobDrainClock
	recorder    sessionEventRecorder
	delegateID  string
	runDone     <-chan struct{}
	releaseStep chan struct{}
	releaseOnce sync.Once
	stop        chan struct{}
}

func (f *drainHoldFixture) releaseProviderCall() {
	f.releaseOnce.Do(func() { close(f.releaseStep) })
}

func newDrainHoldFixture(t *testing.T) *drainHoldFixture {
	t.Helper()
	stepHeld := make(chan struct{})
	releaseStep := make(chan struct{})
	drainClock := newOwnedJobDrainClock()
	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "held-shell",
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"held shell","mode":"background"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			close(stepHeld)
			<-releaseStep
			return agenttest.FinalResponse("waiting for the held shell")
		},
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("held shell handled")
		},
	}...)
	client := llm.NewClient()
	client.Register(adapter)
	env := newHeldJobEnvironment(t.TempDir())
	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		clock:            drainClock,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	f := &drainHoldFixture{
		parent:      parent,
		env:         env,
		drainClock:  drainClock,
		releaseStep: releaseStep,
		stop:        make(chan struct{}),
	}
	stream := parent.Events()
	go func() {
		for {
			select {
			case event, ok := <-stream:
				if !ok {
					return
				}
				f.recorder.record(event)
			case <-f.stop:
				return
			}
		}
	}()
	// Cleanups run in reverse of registration, so the run order is: stop the
	// recorder, release the blocked provider step, release the held shell,
	// then close the session. The step must be released before Close or the
	// delegate's stop spends its join budget on a channel that ignores
	// cancellation, and the shell must be gone before the session's state
	// directory is removed.
	t.Cleanup(parent.Close)
	t.Cleanup(env.releaseJob)
	t.Cleanup(f.releaseProviderCall)
	t.Cleanup(func() { close(f.stop) })

	result := parent.createDelegate(context.Background(), delegateArgs{Task: "run a held background shell"})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatalf("transcriptsearch.DecodeRef(%q): %v", result.TranscriptRef, err)
	}
	child := parent.subagents.get(childID)
	if child == nil {
		t.Fatalf("subagent %s not found", childID)
	}
	f.child = child
	f.delegateID = result.DelegateID
	child.mu.Lock()
	f.runDone = child.done
	child.mu.Unlock()

	select {
	case <-env.started:
	case <-time.After(30 * time.Second):
		t.Fatal("the child shell did not start")
	}
	select {
	case <-stepHeld:
	case <-time.After(30 * time.Second):
		t.Fatal("the child did not reach its provider call after starting the shell")
	}
	return f
}

// recordedHoldFrames returns the delegate/updated payloads the parent's own
// stream carried for delegateID, in order.
func recordedHoldFrames(recorder *sessionEventRecorder, delegateID string) []events.DelegateUpdatedData {
	var out []events.DelegateUpdatedData
	for _, event := range recorder.snapshot() {
		if event.Kind != events.EventDelegateUpdated {
			continue
		}
		data, ok := event.Data.(events.DelegateUpdatedData)
		if !ok || data.DelegateID != delegateID {
			continue
		}
		out = append(out, data)
	}
	return out
}

// The negative that pins what the count cannot say: a delegate that is
// genuinely still working, with a real background shell of its own running, is
// NOT held by its drain. Its row must say nothing — no hold, no count — so the
// wait cannot be satisfied by "always report something", and a reader is not
// told a working delegate is parked.
func TestDelegateActivityRowMidTurnWithAShellReportsNoHold(t *testing.T) {
	t.Parallel()
	fixture := newDrainHoldFixture(t)

	// The shell really is running, so the row's silence is a statement about
	// the hold and not about a missing job.
	liveOwnedShellJobID(t, fixture.child.sess.jobManager)
	row := requireDelegateActivityRow(t, delegateActivityRows(t, fixture.parent), fixture.delegateID)
	if row.Terminal {
		t.Fatal("the mid-turn delegate's row reads terminal; the negative needs a live row")
	}
	if row.DrainHeldByJobs {
		t.Fatal("row drainHeldByJobs is set on a delegate still mid-turn; a running shell is not a drain hold")
	}
	if row.RunningJobCount != 0 || row.OldestRunningJobStartedAt != "" {
		t.Fatalf("row states count %d / oldest %q on a delegate with no hold, want both absent",
			row.RunningJobCount, row.OldestRunningJobStartedAt)
	}
}

// A row already loaded before the drain takes hold must learn the wait without
// a repeat read, and learn that it ended (#6693). Entering the drain appends no
// durable delegate event and moves no durable field, so the frame published on
// the hold transition is the only carrier: this asserts the same payload a
// loaded client row applies, in order, held then cleared.
func TestDelegateActivityRowLearnsTheDrainHoldWithoutARepeatRead(t *testing.T) {
	t.Parallel()
	fixture := newDrainHoldFixture(t)

	// The loaded row, read while the delegate is still mid-turn.
	before := requireDelegateActivityRow(t, delegateActivityRows(t, fixture.parent), fixture.delegateID)
	if before.DrainHeldByJobs {
		t.Fatal("the row already reports a hold before the drain started; the test cannot show a transition")
	}

	// End the provider call. The child's turn now finishes with its own shell
	// still running, so its finalization drain takes the run and holds it.
	fixture.releaseProviderCall()
	testwait.Until(t, "a pushed frame to carry the drain hold", func() bool {
		for _, frame := range recordedHoldFrames(&fixture.recorder, fixture.delegateID) {
			if frame.DrainHeldByJobs {
				return true
			}
		}
		return false
	})

	var held events.DelegateUpdatedData
	for _, frame := range recordedHoldFrames(&fixture.recorder, fixture.delegateID) {
		if frame.DrainHeldByJobs {
			held = frame
			break
		}
	}
	if held.RunningJobCount != 1 {
		t.Fatalf("held frame runningJobCount = %d, want the one job the drain waits on", held.RunningJobCount)
	}
	if _, err := time.Parse(time.RFC3339Nano, held.OldestRunningJobStartedAt); err != nil {
		t.Fatalf("held frame oldestRunningJobStartedAt = %q, want an RFC3339Nano start: %v", held.OldestRunningJobStartedAt, err)
	}

	// The read agrees with the frame the client applied: one fact, two carriers.
	during := requireDelegateActivityRow(t, delegateActivityRows(t, fixture.parent), fixture.delegateID)
	if !during.DrainHeldByJobs || during.RunningJobCount != held.RunningJobCount ||
		during.OldestRunningJobStartedAt != held.OldestRunningJobStartedAt {
		t.Fatalf("read row (hold %v, count %d, oldest %q) disagrees with the pushed frame (hold %v, count %d, oldest %q)",
			during.DrainHeldByJobs, during.RunningJobCount, during.OldestRunningJobStartedAt,
			held.DrainHeldByJobs, held.RunningJobCount, held.OldestRunningJobStartedAt)
	}

	// Let the shell finish. The drain releases the run, and a later frame says
	// the hold is gone, so a loaded row does not keep claiming the wait.
	fixture.env.releaseJob()
	select {
	case <-fixture.runDone:
	case <-time.After(30 * time.Second):
		t.Fatal("the delegate run did not finish after its shell completed")
	}
	testwait.Until(t, "a frame after the hold that no longer carries it", func() bool {
		seenHeld := false
		for _, frame := range recordedHoldFrames(&fixture.recorder, fixture.delegateID) {
			if frame.DrainHeldByJobs {
				seenHeld = true
				continue
			}
			if seenHeld {
				return true
			}
		}
		return false
	})
}

// The hold is a per-row fact whose samples can overtake each other on the way
// to a client, and the projection revision cannot order them: both edges arrive
// at the revision the row already carries. The source assigns a sequence where
// it samples the hold, and every carrier must report the same number for the
// same sample — otherwise a client has no order to obey and a delayed sample
// wins (#6693).
func TestDelegateDrainHoldCarriesItsSourceSequence(t *testing.T) {
	t.Parallel()
	fixture := newDrainHoldFixture(t)

	fixture.releaseProviderCall()
	testwait.Until(t, "a pushed frame to carry the drain hold", func() bool {
		for _, frame := range recordedHoldFrames(&fixture.recorder, fixture.delegateID) {
			if frame.DrainHeldByJobs {
				return true
			}
		}
		return false
	})

	var held events.DelegateUpdatedData
	for _, frame := range recordedHoldFrames(&fixture.recorder, fixture.delegateID) {
		if frame.DrainHeldByJobs {
			held = frame
			break
		}
	}
	if held.HoldSequence == 0 {
		t.Fatal("the held frame carries no hold sequence; a client would have no order to apply")
	}

	// The read samples the same unchanged hold, so it must reuse the sequence
	// rather than mint a new one: one fact, one order, whichever carrier.
	during := requireDelegateActivityRow(t, delegateActivityRows(t, fixture.parent), fixture.delegateID)
	if during.HoldSequence != held.HoldSequence {
		t.Fatalf("read row holdSequence = %d while the frame said %d; the two carriers disagree about the same sample",
			during.HoldSequence, held.HoldSequence)
	}

	// The release is a later sample of the same hold, so it must carry a later
	// sequence: a client that saw the wait can then tell the clearing is newer.
	fixture.env.releaseJob()
	select {
	case <-fixture.runDone:
	case <-time.After(30 * time.Second):
		t.Fatal("the delegate run did not finish after its shell completed")
	}
	testwait.Until(t, "a frame after the hold that no longer carries it", func() bool {
		seenHeld := false
		for _, frame := range recordedHoldFrames(&fixture.recorder, fixture.delegateID) {
			if frame.DrainHeldByJobs {
				seenHeld = true
				continue
			}
			if seenHeld {
				return true
			}
		}
		return false
	})
	var cleared events.DelegateUpdatedData
	seenHeld := false
	for _, frame := range recordedHoldFrames(&fixture.recorder, fixture.delegateID) {
		if frame.DrainHeldByJobs {
			seenHeld = true
			continue
		}
		if seenHeld {
			cleared = frame
			break
		}
	}
	if cleared.HoldSequence <= held.HoldSequence {
		t.Fatalf("the clearing frame's holdSequence = %d, want later than the held sample's %d; a client would treat the release as stale",
			cleared.HoldSequence, held.HoldSequence)
	}
}

// twoShellDrainEnvironment releases its shells one at a time, so a delegate can
// be left parked in its drain on a second owned shell after the first finishes.
// The single-shell heldJobEnvironment cannot express that: releasing its only
// shell ends the drain, and the drain's own exit publishes the frame.
type twoShellDrainEnvironment struct {
	execenv.ExecutionEnvironment
	firstStarted  chan struct{}
	secondStarted chan struct{}
	releaseFirst  chan struct{}
	releaseSecond chan struct{}
	firstOnce     sync.Once
	secondOnce    sync.Once
	startMu       sync.Mutex
	started       int
}

func newTwoShellDrainEnvironment(dir string) *twoShellDrainEnvironment {
	return &twoShellDrainEnvironment{
		ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir),
		firstStarted:         make(chan struct{}),
		secondStarted:        make(chan struct{}),
		releaseFirst:         make(chan struct{}),
		releaseSecond:        make(chan struct{}),
	}
}

func (e *twoShellDrainEnvironment) finishFirst() {
	e.firstOnce.Do(func() { close(e.releaseFirst) })
}

func (e *twoShellDrainEnvironment) finishSecond() {
	e.secondOnce.Do(func() { close(e.releaseSecond) })
}

func (e *twoShellDrainEnvironment) StreamCommand(_ context.Context, _, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	e.startMu.Lock()
	e.started++
	which := e.started
	e.startMu.Unlock()
	started := e.firstStarted
	release := e.releaseFirst
	label := "first"
	if which > 1 {
		started = e.secondStarted
		release = e.releaseSecond
		label = "second"
	}
	close(started)
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-release
			_, _ = out.Write([]byte(label + " shell complete"))
			return 0, nil
		},
		Signal: func() {
			e.finishFirst()
			e.finishSecond()
		},
	}, nil
}

// One of two owned shells finishing changes the hold's phrasing without moving
// drainHeld or any durable delegate field, so nothing else publishes it. A row
// already loaded must still learn that the wait dropped from two jobs to one,
// and must stop claiming a shell wait once only descendant work is left (#6693).
//
// The fixture drives a real owned shell to completion and asserts the frame the
// parent's stream carried afterwards; the read is the independent check that
// the same fact is what the source now reports.
func TestOwnedShellLeavingTheRunningMapPublishesTheHold(t *testing.T) {
	t.Parallel()
	env := newTwoShellDrainEnvironment(t.TempDir())
	stepHeld := make(chan struct{})
	releaseStep := make(chan struct{})
	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "first-shell",
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"first shell","mode":"background"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "second-shell",
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"second shell","mode":"background"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			close(stepHeld)
			<-releaseStep
			return agenttest.FinalResponse("both shells started")
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("owned shells handled") },
	}...)
	client := llm.NewClient()
	client.Register(adapter)
	parent, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		clock:            newOwnedJobDrainClock(),
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	var recorder sessionEventRecorder
	stop := make(chan struct{})
	var releaseStepOnce sync.Once
	releaseProviderStep := func() { releaseStepOnce.Do(func() { close(releaseStep) }) }
	stream := parent.Events()
	go func() {
		for {
			select {
			case event, ok := <-stream:
				if !ok {
					return
				}
				recorder.record(event)
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(parent.Close)
	t.Cleanup(env.finishSecond)
	t.Cleanup(env.finishFirst)
	t.Cleanup(func() {
		releaseProviderStep()
		close(stop)
	})

	result := parent.createDelegate(context.Background(), delegateArgs{Task: "run two held background shells"})
	if result.Err != nil {
		t.Fatalf("createDelegate: %v", result.Err)
	}
	select {
	case <-env.secondStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("the delegate never started its second shell")
	}
	select {
	case <-stepHeld:
	case <-time.After(30 * time.Second):
		t.Fatal("the delegate did not reach its provider call after starting both shells")
	}

	// End the turn: both owned shells are still running, so the drain takes the
	// run and holds it on two jobs.
	releaseProviderStep()
	testwait.Until(t, "a pushed frame carrying the two-job hold", func() bool {
		for _, frame := range recordedHoldFrames(&recorder, result.DelegateID) {
			if frame.DrainHeldByJobs && frame.RunningJobCount == 2 {
				return true
			}
		}
		return false
	})
	heldCount := len(recordedHoldFrames(&recorder, result.DelegateID))

	// The first shell finishes; the second keeps the drain parked, so the drain
	// publishes nothing and drainHeld does not move. Only the removal itself can
	// tell a loaded row that the wait shrank to one job.
	env.finishFirst()
	testwait.Until(t, "a frame reporting the reduced hold", func() bool {
		for _, frame := range recordedHoldFrames(&recorder, result.DelegateID)[heldCount:] {
			if frame.DrainHeldByJobs && frame.RunningJobCount == 1 {
				return true
			}
		}
		return false
	})

	// The read agrees with the frame, so the two carriers cannot drift.
	row := requireDelegateActivityRow(t, delegateActivityRows(t, parent), result.DelegateID)
	if !row.DrainHeldByJobs || row.RunningJobCount != 1 {
		t.Fatalf("read row after the first shell left = hold %v, count %d; want the one-job hold",
			row.DrainHeldByJobs, row.RunningJobCount)
	}

	// The second shell ends the drain entirely, so the row stops claiming it.
	// Only a clear published after this point counts: finishing the first shell
	// can also publish a temporary clear while the drain runs a notification
	// turn, and that clear says nothing about the second shell having left.
	beforeSecond := len(recordedHoldFrames(&recorder, result.DelegateID))
	env.finishSecond()
	// Synchronize on the read, which is the state the running map actually
	// reports, rather than on a frame: a clear published before finalization
	// removed the second shell would let the assertion run while the row still
	// legitimately holds one job.
	var done appwire.SessionDelegate
	testwait.Until(t, "a read row that no longer reports the shell wait", func() bool {
		done = requireDelegateActivityRow(t, delegateActivityRows(t, parent), result.DelegateID)
		return !done.DrainHeldByJobs && done.RunningJobCount == 0
	})

	// And the frame the second shell's completion published says the same, so
	// the two carriers cannot drift.
	testwait.Until(t, "a frame from the second shell's completion that no longer holds", func() bool {
		for _, frame := range recordedHoldFrames(&recorder, result.DelegateID)[beforeSecond:] {
			if !frame.DrainHeldByJobs && frame.RunningJobCount == 0 {
				return true
			}
		}
		return false
	})
}

// The drain parks the run on its owned jobs, but it also runs turns to handle a
// completion or its own announcement. During such a turn the delegate is
// working, so its row must stop claiming the shell wait and say what the turn
// is doing; the wait resumes as the drain parks again. Without this a fresh read
// in that window replaces the delegate's current work with the wait.
func TestDrainTurnSuspendsTheRowHoldAndRestoresIt(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("idle") },
	}...))
	session, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: stateDir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(session.Close)

	// The parking hold, as the finalization drain sets it.
	session.drainHeld.Store(true)
	seen := make([]bool, 0, 1)
	wrapped := session.drainTurnHidesHold(func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		seen = append(seen, session.drainHeld.Load())
		return "turn done", nil
	})
	res, err := wrapped(t.Context(), "", nil, EntryNotification)
	if err != nil {
		t.Fatalf("the wrapped drain turn failed: %v", err)
	}
	if res != "turn done" {
		t.Fatalf("the wrapped turn returned %q, want the turn's own result", res)
	}
	if len(seen) != 1 || seen[0] {
		t.Fatalf("the hold during the turn = %v, want it suspended for the whole turn", seen)
	}
	if !session.drainHeld.Load() {
		t.Fatal("the hold was not restored after the turn; the row would stop reporting a wait that still holds")
	}

	// A session that was not parked keeps it clear: the wrapper restores what it
	// found rather than asserting the hold.
	session.drainHeld.Store(false)
	var duringClear bool
	if _, err := session.drainTurnHidesHold(func(context.Context, string, []ImageAttachment, EntryKind) (string, error) {
		duringClear = session.drainHeld.Load()
		return "", nil
	})(t.Context(), "", nil, EntryNotification); err != nil {
		t.Fatalf("the wrapped turn failed: %v", err)
	}
	if duringClear || session.drainHeld.Load() {
		t.Fatal("the wrapper set a hold on a session that was not parked")
	}
}

// A concurrent delegate list read between a descendant's durable update and
// changedDrainHoldAncestorsLocked must not suppress the ancestor's hold update
// in the subsequent publication.
func TestChangedDrainHoldAncestorsSurvivesInterleavedRead(t *testing.T) {
	t.Parallel()
	tree := newRealDelegateTree(t, nil)
	c := tree.c
	// newRealDelegateTree returns when the tree's first generations finish,
	// but the grandchild's result then starts a successor generation of the
	// parent whose own drain edge clears drainHeld and publishes the parent's
	// row. Join the tree's detached senders so the holds this test drives are
	// the only publications in play; otherwise a loaded runner lands that one
	// between the baseline emission and the recompute, and the recompute sees
	// the cleared sample already published.
	tree.s.sendersWG.Wait()

	// Reopen the grandchild and park the middle parent in its drain, then
	// publish the parent's one-subagent hold so the baseline matches a live run.
	c.mu.Lock()
	if _, err := c.appendLocked(delegateControllerRunStartedEvent(tree.grandchildID, 2, delegatestore.TriggerOwnerInput, time.Now().UTC())); err != nil {
		c.mu.Unlock()
		t.Fatalf("reopen grandchild: %v", err)
	}
	tree.parentRuntime.drainHeld.Store(true)
	parentPlan := c.capturedPlanLocked(tree.parent.DelegateID)
	c.mu.Unlock()
	c.emitDelegateUpdate(parentPlan)
	drainPendingEvents(tree.s)

	// Finish the grandchild durably, changing the parent's hold from 1 subagent
	// to 0, then simulate a concurrent ListActivityDelegates read sampling the
	// parent's hold before changedDrainHoldAncestorsLocked runs for the emission.
	c.mu.Lock()
	pkt := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"done"`)}
	if _, err := c.appendLocked(delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: tree.grandchildID, generation: 2}),
		delegatestore.OutcomeCompleted,
		delegatestore.DispositionReported,
		"",
		time.Now().UTC(),
		delegatetree.DeliveryID(tree.grandchildID, 2),
		&pkt,
	)); err != nil {
		c.mu.Unlock()
		t.Fatalf("finish grandchild: %v", err)
	}
	grandchildPlan := c.capturedPlanLocked(tree.grandchildID)
	readSample, readSeq := c.drainHoldForDelegateLocked(tree.parent.DelegateID)
	if readSample != (delegateHoldSample{}) || readSeq == 0 {
		c.mu.Unlock()
		t.Fatalf("interleaved read sample=%+v seq=%d, want zero clearing sample with nonzero sequence", readSample, readSeq)
	}
	ancestors := c.changedDrainHoldAncestorsLocked(grandchildPlan.rows)
	c.mu.Unlock()

	if len(ancestors) != 1 || ancestors[0].id != tree.parent.DelegateID {
		t.Fatalf("changedDrainHoldAncestorsLocked = %+v, want [%s] even after interleaved read", ancestors, tree.parent.DelegateID)
	}

	c.emitDelegateUpdate(grandchildPlan)
	updates := drainRootDelegateUpdates(tree.s, tree.parent.DelegateID)
	if len(updates) == 0 || updates[len(updates)-1].HoldSequence != readSeq {
		t.Fatalf("emitted ancestor updates = %+v, want clearing HoldSequence %d matching interleaved read", updates, readSeq)
	}
}
