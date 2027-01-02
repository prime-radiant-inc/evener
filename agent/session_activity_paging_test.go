package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/appwire"
)

func TestSessionActivityPageBudgetEscapedRowsRemainReachable(t *testing.T) {
	t.Parallel()
	const total = 75
	for _, resource := range []string{"delegates", "jobs", "watches"} {
		t.Run(resource, func(t *testing.T) {
			stateDir := t.TempDir()
			root := "escapedbudget"
			ref := bucketref.RefFor("", root)
			savePastActivityMeta(t, stateDir, root, "Root")
			prose := strings.Repeat("<>&界\"\\\n", 600)
			prefix := ""
			if resource == "delegates" {
				prefix = "dlg_budget_"
				descriptors := make([]delegatestore.Descriptor, total)
				for i := range descriptors {
					descriptors[i] = pastStableDescriptor(root, fmt.Sprintf("childbudget_%03d", i), prose)
					descriptors[i].Description = prose
				}
				writePastDelegates(t, stateDir, root, descriptors...)
			} else {
				if err := os.MkdirAll(jobmgr.JobsDir(stateDir, root), 0o700); err != nil {
					t.Fatal(err)
				}
				store, err := jobstore.Open(filepath.Join(jobmgr.JobsDir(stateDir, root), "jobs.jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				defer store.Close()
				batch := make([]jobstore.Event, total)
				for i := range batch {
					at := time.Unix(int64(i+1), 0).UTC()
					if resource == "jobs" {
						prefix = "job_budget_"
						batch[i] = jobstore.Event{Kind: jobstore.EventJobStarted, JobID: fmt.Sprintf("%s%03d", prefix, i), TS: at, StartedAt: &at, Type: jobstore.JobShell, Background: true, OwnerSessionID: root, Description: prose, Command: prose, Task: prose}
					} else {
						prefix = "watch_budget_"
						batch[i] = jobstore.Event{Kind: jobstore.EventWatchRegistered, WatchID: fmt.Sprintf("%s%03d", prefix, i), TS: at, Watch: &jobstore.WatchEvent{Generation: "g", OwnerSessionID: root, VisibleSessionID: root, Target: "timer", ConfigHash: "hash", Config: &jobstore.WatchConfigSnapshot{Target: "timer", ReceiverSessionID: root, Note: prose, RepeatSeconds: 3}}}
					}
				}
				if err := store.AppendBatch(batch); err != nil {
					t.Fatal(err)
				}
			}
			params := appwire.SessionActivityListParams{Ref: ref, Scope: appwire.SessionActivityScopeSession, Limit: 200}
			// A single cold-source work unit must yield before publishing a partial
			// index. The public loader then resumes that same admitted walk.
			read, err := retainedActivityRead(t.Context(), stateDir, root, appwire.SessionActivityReadParams{Ref: ref, Scope: params.Scope})
			if err != nil {
				t.Fatal(err)
			}
			read.budget = 1
			var cold appwire.SessionActivityPage
			var coldRows int
			switch resource {
			case "delegates":
				value, readErr := read.delegatesPage(t.Context(), params)
				cold, coldRows, err = value.Page, len(value.Delegates), readErr
			case "jobs":
				value, readErr := read.jobsPage(t.Context(), params)
				cold, coldRows, err = value.Page, len(value.Jobs), readErr
			default:
				value, readErr := read.watchesPage(t.Context(), params)
				cold, coldRows, err = value.Page, len(value.Watches), readErr
			}
			read.index.release()
			if err != nil || read.budget != 0 || coldRows != 0 || cold.Complete || cold.NextCursor == "" {
				t.Fatalf("single work unit leaked partial rows: budget=%d rows=%d page=%+v err=%v", read.budget, coldRows, cold, err)
			}
			params.Cursor = cold.NextCursor
			seen := 0
			complete, byteReduced := false, false
			for range 200 {
				var response any
				var page appwire.SessionActivityPage
				var ids []string
				switch resource {
				case "delegates":
					value, err := LoadSessionActivityDelegates(t.Context(), stateDir, root, params)
					if err != nil {
						t.Fatal(err)
					}
					response, page = value, value.Page
					for _, row := range value.Delegates {
						if row.OwnerRef != ref || row.RootRef != ref || row.ChildRef != "local:child"+strings.TrimPrefix(row.DelegateID, "dlg_") {
							t.Fatalf("delegate lost authority: %+v", row)
						}
						ids = append(ids, row.DelegateID)
					}
				case "jobs":
					value, err := LoadSessionActivityJobs(t.Context(), stateDir, root, params)
					if err != nil {
						t.Fatal(err)
					}
					response, page = value, value.Page
					for _, row := range value.Jobs {
						if row.OwnerRef != ref || row.OwnerSessionID != root {
							t.Fatalf("job lost authority: %+v", row)
						}
						ids = append(ids, row.JobID)
					}
				default:
					value, err := LoadSessionActivityWatches(t.Context(), stateDir, root, params)
					if err != nil {
						t.Fatal(err)
					}
					response, page = value, value.Page
					for _, row := range value.Watches {
						if row.OwnerRef != ref || row.ReceiverRef != ref || len(row.Watch.Cadence) != 1 || row.Watch.Cadence[0].Seconds != 3 {
							t.Fatalf("watch lost receiver/cadence: %+v", row)
						}
						ids = append(ids, row.Watch.ID)
					}
				}
				encoded, err := json.Marshal(response)
				if err != nil || len(encoded) > activityquery.PageBytes {
					t.Fatalf("public envelope bytes=%d err=%v", len(encoded), err)
				}
				for _, id := range ids {
					want := fmt.Sprintf("%s%03d", prefix, total-1-seen)
					if id != want {
						t.Fatalf("candidate lost, duplicated or reordered: got=%s want=%s", id, want)
					}
					seen++
				}
				byteReduced = byteReduced || (len(ids) > 0 && len(ids) < params.Limit && !page.Complete)
				if page.Complete {
					complete = true
					break
				}
				if page.NextCursor == "" || page.NextCursor == params.Cursor {
					t.Fatal("continuation did not advance")
				}
				params.Cursor = page.NextCursor
			}
			if !complete || seen != total || !byteReduced {
				t.Fatalf("bounded paging complete=%v rows=%d byteReduced=%v", complete, seen, byteReduced)
			}
		})
	}
}

// TestSessionActivityIntentDenseDelegateJournalPagesUnderTheColdBudget pins the
// compatibility contract: one fold work unit per stated tool call, so a
// journal dense with intent events — a tool-heavy run — turns a retained read
// that once completed in one pass into a valid multi-page continuation.
// Following the pages as a client must serve every delegate exactly once with
// the dense journal's row carrying the newest stated line of its interrupted
// open run: no row is silently excluded by the exhausted budget.
func TestSessionActivityIntentDenseDelegateJournalPagesUnderTheColdBudget(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	root := "intentsdense"
	ref := bucketref.RefFor("", root)
	savePastActivityMeta(t, stateDir, root, "Root")
	const total = 5
	const calls = 2_000
	descriptors := make([]delegatestore.Descriptor, total)
	for i := range descriptors {
		descriptors[i] = pastStableDescriptor(root, fmt.Sprintf("childdense_%03d", i), "dense run")
	}
	writePastDelegates(t, stateDir, root, descriptors...)

	// The dense journal: the newest delegate's generation opens, states one
	// intent per tool call — created, started and stated events together pass
	// the 2,000-unit cold budget — and the daemon dies mid-run, so the row
	// must serve the folded line of the interrupted open generation. The id
	// follows writePastDelegates's own rule for descriptor ids.
	denseID := "dlg_" + strings.TrimPrefix(descriptors[total-1].ChildSessionID, "child")
	path := filepath.Join(jobmgr.JobsDir(stateDir, root), "delegates.jsonl")
	existing, err := delegatestore.ReadEvents(path)
	if err != nil {
		t.Fatal(err)
	}
	live, err := delegatestore.Fold(existing)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Unix(100, 0).UTC()
	dense := make([]delegatestore.Event, 0, calls+1)
	dense = append(dense, delegatestore.Event{
		Kind:       delegatestore.EventDelegateRunStarted,
		DelegateID: denseID,
		TS:         started,
		RunStarted: &delegatestore.RunStarted{Generation: 1, Trigger: delegatestore.TriggerInitial, StartedAt: started},
	})
	for i := range calls {
		dense = append(dense, delegatestore.Event{
			Kind:       delegatestore.EventDelegateIntentStated,
			DelegateID: denseID,
			TS:         started.Add(time.Duration(i) * time.Second),
			IntentStated: &delegatestore.IntentStated{
				Generation: 1,
				Intent:     fmt.Sprintf("Reading file %04d.", i),
			},
		})
	}
	journal, err := delegatestore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := journal.AppendBatch(live, dense); err != nil {
		_ = journal.Close()
		t.Fatal(err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}

	params := appwire.SessionActivityListParams{Ref: ref, Scope: appwire.SessionActivityScopeSession, Limit: 200}
	seen := make(map[string]bool, total)
	paged := false
	var denseIntent string
	for range 200 {
		response, err := LoadSessionActivityDelegates(t.Context(), stateDir, root, params)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(response)
		if err != nil || len(encoded) > activityquery.PageBytes {
			t.Fatalf("page bytes=%d err=%v", len(encoded), err)
		}
		for _, row := range response.Delegates {
			if seen[row.DelegateID] {
				t.Fatalf("delegate %s served on two pages", row.DelegateID)
			}
			seen[row.DelegateID] = true
			if row.DelegateID == denseID {
				denseIntent = row.LatestIntent
			}
		}
		if response.Page.Complete {
			break
		}
		if response.Page.NextCursor == "" || response.Page.NextCursor == params.Cursor {
			t.Fatal("continuation did not advance")
		}
		paged = true
		params.Cursor = response.Page.NextCursor
	}
	if len(seen) != total {
		t.Fatalf("cold pages served %d delegates, want %d with none excluded", len(seen), total)
	}
	if !paged {
		t.Fatal("a journal past the cold budget completed in one pass; the test no longer exercises the continuation")
	}
	if denseIntent != fmt.Sprintf("Reading file %04d.", calls-1) {
		t.Fatalf("the dense journal's row carried %q, want the newest stated line of the interrupted run", denseIntent)
	}
}

func TestSessionActivityCanceledFoldResumesWithoutDuplicateCreation(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "canceledfold"
	savePastActivityMeta(t, stateDir, id, "Root")
	writeActivityJobLogFast(t, stateDir, id, 31)
	index, err := acquireSessionActivityIndex(t.Context(), stateDir+"\x00"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	index.release()
	ctx := &sessionActivityCancelDuringFold{Context: t.Context(), index: index, owner: id}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id)}
	if _, err = LoadSessionActivityJobs(ctx, stateDir, id, params); !errors.Is(err, context.Canceled) {
		t.Fatalf("fold cancellation=%v", err)
	}
	response, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(response.Jobs) != 31 || !response.Page.Complete {
		t.Fatalf("resume lost accepted events: rows=%d page=%+v", len(response.Jobs), response.Page)
	}
}

type sessionActivityCancelDuringFold struct {
	context.Context
	index     *sessionActivityIndex
	owner     string
	delegates bool
}

func (ctx *sessionActivityCancelDuringFold) Err() error {
	if ctx.delegates && len(ctx.index.Delegates) >= 5 {
		return context.Canceled
	}
	if source := ctx.index.Jobs[ctx.owner]; source != nil && len(source.Jobs) >= 5 {
		return context.Canceled
	}
	return ctx.Context.Err()
}

func TestSessionActivity451JobsPreserveMembershipAndCurrentStatus(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "pagingjobs"
	savePastActivityMeta(t, stateDir, id, "Root")
	path := writeActivityJobLogFast(t, stateDir, id, 451)
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id), Limit: 73}
	first, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Jobs) != 73 || first.Page.Complete {
		t.Fatalf("first rows=%d page=%+v", len(first.Jobs), first.Page)
	}
	store, err := jobstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	at := time.Unix(1_700_000_000, 0).UTC()
	if err = store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_new", Type: jobstore.JobShell, Background: true, OwnerSessionID: id, TS: at, StartedAt: &at}); err != nil {
		t.Fatal(err)
	}
	if err = store.Append(jobstore.Event{Kind: jobstore.EventJobFinished, JobID: "job_000000", Status: jobstore.StatusFailed, TerminalGen: "failed", TS: at}); err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, row := range first.Jobs {
		seen[row.JobID] = true
	}
	params.Cursor = first.Page.NextCursor
	updated := false
	for attempts := 0; params.Cursor != "" && attempts < 20; attempts++ {
		page, readErr := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
		if readErr != nil {
			t.Fatal(readErr)
		}
		for _, row := range page.Jobs {
			if seen[row.JobID] {
				t.Fatalf("duplicate %s", row.JobID)
			}
			seen[row.JobID] = true
			if row.JobID == "job_000000" {
				updated = row.Status == "failed"
			}
		}
		params.Cursor = page.Page.NextCursor
	}
	if len(seen) != 451 || seen["job_new"] || !updated {
		t.Fatalf("membership=%d new=%v updated=%v", len(seen), seen["job_new"], updated)
	}
	params.Cursor = ""
	fresh, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Jobs) == 0 || fresh.Jobs[0].JobID != "job_new" {
		t.Fatalf("refresh did not include new member: %+v", fresh)
	}
}

func TestSessionActivityColdProgressAndWarmReadCost(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "coldprogress"
	savePastActivityMeta(t, stateDir, id, "Root")
	writeActivityJobLogFast(t, stateDir, id, 2001)
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id), Limit: 200}
	summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, appwire.SessionActivityReadParams{Ref: params.Ref})
	if err != nil {
		t.Fatal(err)
	}
	if summary.Jobs.Known {
		t.Fatal("cold badge pretended to know history")
	}
	index, err := acquireSessionActivityIndex(t.Context(), stateDir+"\x00"+id, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(index.Jobs) != 0 || index.DelegateCursor.Journal.Offset != 0 {
		t.Fatal("summary scanned activity journals")
	}
	index.release()
	first, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Jobs) != 0 || first.Page.Complete || first.Page.NextCursor == "" {
		t.Fatalf("cold prefix published as current outcome: %+v", first)
	}
	if count := len(index.Jobs[id].Jobs); count != 2000 {
		t.Fatalf("cold work count=%d", count)
	}
	params.Cursor = first.Page.NextCursor
	second, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Jobs) != 200 || second.Page.NextCursor == params.Cursor {
		t.Fatalf("continuation failed to progress: %+v", second.Page)
	}
	offset := index.Jobs[id].Cursor.Journal.Offset
	scanCalls := index.scanCalls
	params.Cursor = second.Page.NextCursor
	if _, err = LoadSessionActivityJobs(t.Context(), stateDir, id, params); err != nil {
		t.Fatal(err)
	}
	if index.Jobs[id].Cursor.Journal.Offset != offset || index.scanCalls != scanCalls {
		t.Fatal("warm page rescanned journal records")
	}
}

func TestSessionActivityCursorsBindResourceScopeAndIncarnation(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "cursoridentity"
	savePastActivityMeta(t, stateDir, id, "Root")
	path := writeActivityJobLogFast(t, stateDir, id, 3)
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id), Limit: 1}
	page, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if err != nil {
		t.Fatal(err)
	}
	params.Cursor = page.Page.NextCursor
	_, err = LoadSessionActivityWatches(t.Context(), stateDir, id, params)
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("cross-resource=%v", err)
	}
	other := params
	other.Scope = appwire.SessionActivityScopeSubtree
	if _, err = LoadSessionActivityJobs(t.Context(), stateDir, id, other); err == nil {
		t.Fatal("cross-scope cursor accepted")
	}
	replacement := path + ".replacement"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(replacement, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	_, err = LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if !errors.As(err, &wire) || wire.Data == nil {
		t.Fatalf("replacement did not stale cursor: %v", err)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadSessionActivityJobs(t.Context(), stateDir, id, params); err == nil {
		t.Fatal("deleted source accepted old cursor")
	}
}

func TestSessionActivityLargeProseKeepsEveryJobReachable(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "largeprose"
	savePastActivityMeta(t, stateDir, id, "Root")
	dir := jobmgr.JobsDir(stateDir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.Open(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	prose := strings.Repeat("界", 7000)
	at := time.Unix(100, 0).UTC()
	batch := make([]jobstore.Event, 451)
	for i := range batch {
		batch[i] = jobstore.Event{Kind: jobstore.EventJobStarted, JobID: fmt.Sprintf("job_large_%04d", i), Type: jobstore.JobShell, Background: true, OwnerSessionID: id, TS: at, StartedAt: &at, Command: prose, Description: prose, Task: prose}
	}
	if err = store.AppendBatch(batch); err != nil {
		t.Fatal(err)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id), Limit: 200}
	seen := make(map[string]bool)
	for range 100 {
		page, readErr := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
		if readErr != nil {
			t.Fatal(readErr)
		}
		raw, marshalErr := json.Marshal(page)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if len(raw) > activityquery.PageBytes {
			t.Fatalf("response bytes=%d", len(raw))
		}
		for _, row := range page.Jobs {
			if seen[row.JobID] {
				t.Fatalf("duplicate %s", row.JobID)
			}
			seen[row.JobID] = true
		}
		if page.Page.Complete {
			break
		}
		if page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor {
			t.Fatal("byte-reduced page stalled")
		}
		params.Cursor = page.Page.NextCursor
	}
	if len(seen) != 451 {
		t.Fatalf("reachable=%d", len(seen))
	}
}

func TestSessionActivityMultiJournalRawInputBudget(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	s := newSession(t, withDir(workspace), withConfig(SessionConfig{StateDir: t.TempDir(), ForceRealIO: true, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, sandboxProber: bwrapCapableProber(workspace)}}))
	c := s.delegateController
	at := time.Unix(100, 0).UTC()
	const sources = 9
	created := make([]delegatestore.Event, 0, sources)
	for i := range sources {
		id := fmt.Sprintf("dlg_budget_%03d", i)
		descriptor := stableToolDescriptor(s, id, "")
		created = append(created, delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, TS: at, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}})
		savePastActivityMetaWithTreeRevision(t, s.stateDir, descriptor.ChildSessionID, "Child", s.ID(), 0)
		dir := jobmgr.JobsDir(s.stateDir, descriptor.ChildSessionID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		store, err := jobstore.Open(filepath.Join(dir, "jobs.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		event := jobstore.Event{Kind: jobstore.EventJobStarted, JobID: fmt.Sprintf("job_budget_%03d", i), Type: jobstore.JobShell, Background: true, OwnerSessionID: descriptor.ChildSessionID, TS: at, StartedAt: &at, Command: strings.Repeat("x", (1<<20)+17)}
		if err = store.Append(event); err != nil {
			t.Fatal(err)
		}
		if err = store.Close(); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	_, err := c.appendLocked(created...)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree}
	index, err := acquireSessionActivityIndex(t.Context(), s.stateDir+"\x00"+s.ID(), c)
	if err != nil {
		t.Fatal(err)
	}
	index.release()
	var seen int
	for range 12 {
		before := index.RawBytes
		page, readErr := s.ListActivityJobs(t.Context(), params)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if readBytes := index.RawBytes - before; readBytes > 4<<20 {
			t.Fatalf("shared actual raw input=%d", readBytes)
		}
		seen += len(page.Jobs)
		if page.Page.Complete {
			break
		}
		if page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor {
			t.Fatal("multi-source byte budget did not advance")
		}
		params.Cursor = page.Page.NextCursor
	}
	if seen != sources {
		t.Fatalf("reachable multi-source jobs=%d", seen)
	}
}

func TestSessionActivityActiveDelegatePrefix(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	at := time.Unix(100, 0).UTC()
	seedStableToolDelegate(t, s, "dlg_a", "", at, at.Add(time.Second))
	seedStableToolRunningDelegate(t, s, "dlg_b", "dlg_a", at)
	seedStableToolDelegate(t, s, "dlg_c", "", at, at.Add(time.Second))
	check := func(id string, scope appwire.SessionActivityScope, want int) {
		t.Helper()
		summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id), Scope: scope})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(summary)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(data, &wire); err != nil || string(wire["activeDelegatePrefix"]) != strconv.Itoa(want) {
			t.Fatalf("want prefix %d, got %s (%v)", want, data, err)
		}
	}
	check(s.ID(), appwire.SessionActivityScopeSubtree, 2)
	check(s.ID(), appwire.SessionActivityScopeSession, 0)
	check("child-dlg_a", appwire.SessionActivityScopeSubtree, 1)
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", "child-dlg_a"), Scope: appwire.SessionActivityScopeSubtree, Limit: 1}
	page, err := s.ListActivityDelegates(t.Context(), params)
	if err != nil || len(page.Delegates) != 1 || page.Delegates[0].DelegateID != "dlg_b" || page.Page.NextCursor == "" {
		t.Fatalf("nested page: %+v, %v", page, err)
	}
	params.Cursor = page.Page.NextCursor
	last, err := s.ListActivityDelegates(t.Context(), params)
	if err != nil || len(last.Delegates) != 0 || !last.Page.Complete {
		t.Fatalf("nested continuation: %+v, %v", last, err)
	}
	if _, err := s.delegateController.FinishGeneration(delegateLease{delegateID: "dlg_b", generation: 1}, delegateFinish{}); err != nil {
		t.Fatal(err)
	}
	check(s.ID(), appwire.SessionActivityScopeSubtree, 0)
}

func TestSessionActivityRetainedDelegateResumeBeforeList(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1}))
	at := time.Unix(100, 0).UTC()
	for _, id := range []string{"dlg_a", "dlg_b"} {
		seedStableToolDelegate(t, s, id, "", at, at.Add(time.Second))
	}
	ref := bucketref.RefFor("", s.ID())
	firstPage := func() {
		t.Helper()
		page, err := LoadSessionActivityDelegates(t.Context(), s.stateDir, s.ID(), appwire.SessionActivityListParams{Ref: ref, Limit: 1})
		if err != nil || len(page.Delegates) != 1 || page.Delegates[0].DelegateID != "dlg_b" || !page.Delegates[0].Terminal || page.Page.NextCursor == "" {
			t.Fatalf("first page: %+v, %v", page, err)
		}
	}
	summary := func() appwire.SessionActivitySummary {
		t.Helper()
		result, err := LoadSessionActivitySummary(t.Context(), s.stateDir, s.ID(), appwire.SessionActivityReadParams{Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	firstPage()
	if got := summary(); got.ActiveDelegatePrefix == nil || *got.ActiveDelegatePrefix != 0 {
		t.Fatalf("settled: %+v", got)
	}
	s.delegateController.mu.Lock()
	_, err := s.delegateController.appendLocked(delegateControllerRunStartedEvent("dlg_a", 2, delegatestore.TriggerOwnerInput, at.Add(2*time.Second)))
	s.delegateController.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if got := summary(); got.Delegates.Known || got.ActiveDelegatePrefix != nil {
		t.Errorf("claimed coverage before folding resume: %+v", got)
	}
	firstPage()
	if got := summary(); got.Delegates.Active != 1 || got.ActiveDelegatePrefix == nil || *got.ActiveDelegatePrefix != 2 {
		t.Fatalf("resumed: %+v", got)
	}
}

// Not parallel: AllocsPerRun counts allocations across the process.
func TestSessionActivityDelegatePageWork(t *testing.T) {
	state := make(delegatestore.State)
	measure := func(size int) float64 {
		for i := len(state); i < size; i++ {
			id := fmt.Sprintf("dlg_%04d", i)
			state[id] = &delegatestore.Aggregate{DelegateID: id, Descriptor: delegatestore.Descriptor{OwnerSessionID: "root", ChildSessionID: "child-" + id}}
		}
		controller := &delegateTreeController{durable: state, activityKeys: activityquery.DelegateKeys(state)}
		index := &sessionActivityIndex{controller: controller}
		return testing.AllocsPerRun(5, func() {
			read := sessionActivityRead{index: index, rootID: "root", scope: appwire.SessionActivityScopeSubtree, budget: activityMaxWorkUnits}
			read.context.SessionID = "root"
			token := activityquery.Token{SessionID: read.context.SessionID, Scope: read.scope, After: controller.activityKeys[size-1]}
			rows, _, err := read.captureDelegateCandidates(t.Context(), appwire.SessionActivityListParams{Limit: 1}, token, &activityquery.Walk{})
			if err != nil || len(rows) != 1 || !rows[0].Included || rows[0].Key != controller.activityKeys[size-2] {
				t.Fatalf("continuation: rows=%v error=%v", rows, err)
			}
		})
	}
	small, large := measure(2), measure(501)
	t.Logf("one-row continuation allocations: 2 delegates %.0f, 501 delegates %.0f", small, large)
	if large > small+5 {
		t.Fatal("page work grew with unrelated history")
	}
}

func TestSessionActivityRetainedAncestryMakesBoundedProgress(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "ancestryroot"
	savePastActivityMeta(t, stateDir, rootID, "Root")
	dir := jobmgr.JobsDir(stateDir, rootID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := delegatestore.Open(filepath.Join(dir, "delegates.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	batch := make([]delegatestore.Event, 2001)
	for i := range batch {
		id := fmt.Sprintf("dlg_ancestry_%04d", i)
		batch[i] = delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, TS: time.Unix(int64(i), 0).UTC(), Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{OwnerSessionID: rootID, VisibleSessionID: rootID, ChildSessionID: "child-" + id, TranscriptRef: "local:child-" + id, ResolvedModel: "gpt-5.2", AgentType: "general", Task: "retained task", Resumable: true, ToolNameCeiling: []string{"communicate"}}}}
	}
	if _, _, err = store.AppendBatch(make(delegatestore.State), batch); err != nil {
		t.Fatal(err)
	}
	childID := batch[2000].Created.Descriptor.ChildSessionID
	savePastActivityMetaWithTreeRevision(t, stateDir, childID, "Child", rootID, 0)
	params := appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", childID)}
	first, err := LoadSessionActivitySummary(t.Context(), stateDir, childID, params)
	if err != nil {
		t.Fatal(err)
	}
	if first.Context.AncestryKnown || first.Context.ParentRef != "" || len(first.Context.Ancestors) != 0 || first.Delegates.Known || first.ActiveDelegatePrefix != nil || first.Context.RootRef != bucketref.RefFor("", rootID) {
		t.Fatalf("pending ancestry implied a root/known collection: %+v", first)
	}
	second, err := LoadSessionActivitySummary(t.Context(), stateDir, childID, params)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Context.AncestryKnown || second.Context.ParentRef != bucketref.RefFor("", rootID) || second.Context.DelegateID != batch[2000].DelegateID || second.Context.Epoch != first.Context.Epoch {
		t.Fatalf("bounded ancestry did not converge: %+v", second)
	}
	page, err := LoadSessionActivityDelegates(t.Context(), stateDir, rootID, appwire.SessionActivityListParams{Ref: bucketref.RefFor("", rootID), Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Delegates) != 1 || page.Delegates[0].ChildRef != params.Ref {
		t.Fatalf("retained owner mismatch: %+v", page)
	}
	warm, err := LoadSessionActivitySummary(t.Context(), stateDir, rootID, appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", rootID)})
	if err != nil || warm.ActiveDelegatePrefix == nil || *warm.ActiveDelegatePrefix != len(batch) {
		t.Fatalf("retained active coverage: %+v, %v", warm, err)
	}
}

func TestSessionActivityCacheLossAndCursorIdentity(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	id := "cacheloss"
	savePastActivityMeta(t, stateDir, id, "Root")
	writeActivityJobLogFast(t, stateDir, id, 3)
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id), Limit: 1}
	first, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if err != nil {
		t.Fatal(err)
	}
	params.Cursor = first.Page.NextCursor
	otherID := "othercursorowner"
	savePastActivityMeta(t, stateDir, otherID, "Other")
	other := params
	other.Ref = bucketref.RefFor("", otherID)
	_, err = LoadSessionActivityJobs(t.Context(), stateDir, otherID, other)
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("cross-session cursor=%v", err)
	}
	malformed := params
	malformed.Cursor = "not-an-authenticated-cursor"
	if _, err = LoadSessionActivityJobs(t.Context(), stateDir, id, malformed); !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
		t.Fatalf("malformed cursor=%v", err)
	}
	// Discard only this fixture's disposable entry, as the bounded LRU does.
	dropSessionActivityIndexCache(stateDir, id)
	_, err = LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if !errors.As(err, &wire) || wire.Data == nil || wire.Data.(appwire.ErrorData).EvenerErrorInfo != appwire.ErrorSessionActivityCursorStale {
		t.Fatalf("cache-loss cursor=%v", err)
	}
	params.Cursor = ""
	fresh, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Jobs) != 1 || fresh.Context.Epoch == first.Context.Epoch {
		t.Fatalf("cache-loss refresh=%+v", fresh)
	}
}

func TestSessionActivityDeepContextCannotExceedResponseBudget(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	c := s.delegateController
	batch := make([]delegatestore.Event, 400)
	parentID := ""
	for i := range batch {
		id := fmt.Sprintf("dlg_deep_%04d", i)
		descriptor := stableToolDescriptor(s, id, parentID)
		descriptor.Description = strings.Repeat("界", 200)
		batch[i] = delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}}
		parentID = id
	}
	c.mu.Lock()
	_, err := c.appendLocked(batch...)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", batch[len(batch)-1].Created.Descriptor.ChildSessionID)}
	queries := map[string]func() (any, error){
		"summary": func() (any, error) {
			return s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref})
		},
		"delegates": func() (any, error) { return s.ListActivityDelegates(t.Context(), params) },
		"jobs":      func() (any, error) { return s.ListActivityJobs(t.Context(), params) },
		"watches":   func() (any, error) { return s.ListActivityWatches(t.Context(), params) },
	}
	for name, query := range queries {
		t.Run(name, func(t *testing.T) {
			page, readErr := query()
			raw, marshalErr := json.Marshal(page)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			var wire appwire.WireError
			if !errors.As(readErr, &wire) || wire.Code != appwire.CodeUnavailable || len(raw) > activityquery.PageBytes {
				t.Fatalf("oversized context: bytes=%d err=%v", len(raw), readErr)
			}
		})
	}
}

func TestSessionActivityCanceledDelegateFoldResumesWithoutReplay(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "canceleddelegates"
	savePastActivityMeta(t, stateDir, rootID, "Root")
	descriptors := make([]delegatestore.Descriptor, 31)
	for i := range descriptors {
		descriptors[i] = pastStableDescriptor(rootID, fmt.Sprintf("childcancel_%04d", i), "retained task")
	}
	writePastDelegates(t, stateDir, rootID, descriptors...)
	index, err := acquireSessionActivityIndex(t.Context(), stateDir+"\x00"+rootID, nil)
	if err != nil {
		t.Fatal(err)
	}
	index.release()
	ctx := &sessionActivityCancelDuringFold{Context: t.Context(), index: index, delegates: true}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", rootID)}
	if _, err = LoadSessionActivityDelegates(ctx, stateDir, rootID, params); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled delegate fold=%v", err)
	}
	got, err := LoadSessionActivityDelegates(t.Context(), stateDir, rootID, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Delegates) != 31 || !got.Page.Complete {
		t.Fatalf("resumed delegate fold lost events: %+v", got)
	}
	seen := make(map[string]bool)
	for _, row := range got.Delegates {
		if seen[row.DelegateID] {
			t.Fatalf("replayed Creation %s", row.DelegateID)
		}
		seen[row.DelegateID] = true
	}
}

func TestSessionActivityLiveDelegateAdmissionMembership(t *testing.T) {
	t.Parallel()
	for _, scope := range []appwire.SessionActivityScope{appwire.SessionActivityScopeSession, appwire.SessionActivityScopeSubtree} {
		for _, laterAt := range []int64{150, 200} {
			t.Run(fmt.Sprintf("%s/%d", scope, laterAt), func(t *testing.T) {
				s := newSession(t)
				c := s.delegateController
				create := func(id, parent string, at int64) {
					t.Helper()
					descriptor := stableToolDescriptor(s, id, parent)
					c.mu.Lock()
					_, err := c.appendLocked(delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, TS: time.Unix(at, 0).UTC(), Created: &delegatestore.DelegateCreated{Descriptor: descriptor}})
					c.mu.Unlock()
					if err != nil {
						t.Fatal(err)
					}
				}
				create("dlg_initial_300", "", 300)
				create("dlg_initial_200", "", 200)
				parent := ""
				if scope == appwire.SessionActivityScopeSubtree {
					parent = "dlg_initial_300"
				}
				create("dlg_initial_100", parent, 100)
				// The tied-clock cases also prove the membership fence is restored
				// from accepted journal events when the controller reopens.
				if laterAt == 200 {
					restored, err := openDelegateTreeController(delegateTreeControllerConfig{store: c.store, rootRuntime: s, rootSessionID: s.ID(), stateDir: c.stateDir})
					if err != nil {
						t.Fatal(err)
					}
					c = restored
					s.delegateController = c
				}
				params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: scope, Limit: 1}
				first, err := s.ListActivityDelegates(t.Context(), params)
				if err != nil {
					t.Fatal(err)
				}
				if len(first.Delegates) != 1 || first.Delegates[0].DelegateID != "dlg_initial_300" || first.Page.NextCursor == "" {
					t.Fatalf("invalid first page: %+v", first)
				}
				create("dlg_a_later", parent, laterAt)
				c.mu.Lock()
				_, err = c.appendLocked(delegateControllerRunStartedEvent("dlg_initial_200", 1, delegatestore.TriggerInitial, time.Unix(400, 0).UTC()))
				c.mu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				params.Cursor = first.Page.NextCursor
				params.Limit = 200
				second, err := s.ListActivityDelegates(t.Context(), params)
				if err != nil {
					t.Fatal(err)
				}
				if len(second.Delegates) != 2 || !second.Page.Complete {
					t.Fatalf("later creation changed membership: %+v", second)
				}
				for _, row := range second.Delegates {
					if row.DelegateID == "dlg_a_later" {
						t.Fatalf("later admission leaked: %+v", second)
					}
					if row.DelegateID == "dlg_initial_200" && row.Phase != "running" {
						t.Fatalf("status update hidden by membership fence: %+v", row)
					}
				}
				params.Cursor = ""
				fresh, err := s.ListActivityDelegates(t.Context(), params)
				if err != nil {
					t.Fatal(err)
				}
				if len(fresh.Delegates) != 4 || !fresh.Page.Complete {
					t.Fatalf("fresh walk omitted later admission: %+v", fresh)
				}
			})
		}
	}
}

func TestSessionActivityUnavailableBranchPreservesHealthyResources(t *testing.T) {
	t.Parallel()
	for _, resource := range []string{"jobs", "watches"} {
		t.Run(resource, func(t *testing.T) {
			s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md")}))
			at := time.Unix(100, 0).UTC()
			var ownerRefs []string
			var badPath string
			var intact []byte
			for _, delegateID := range []string{"dlg_healthy", "dlg_unavailable"} {
				ownerID, store := newSessionActivityChildJournal(t, s, delegateID, at)
				ownerRefs = append(ownerRefs, bucketref.RefFor("", ownerID))
				event := jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_equal", Type: jobstore.JobShell, Background: true, OwnerSessionID: ownerID, TS: at, StartedAt: &at}
				if resource == "watches" {
					event = jobstore.Event{Kind: jobstore.EventWatchRegistered, WatchID: "watch_equal", TS: at, Watch: &jobstore.WatchEvent{
						Generation: "g", OwnerSessionID: ownerID, VisibleSessionID: ownerID, Target: "timer", ConfigHash: "hash",
						Config: &jobstore.WatchConfigSnapshot{Target: "timer", ReceiverSessionID: ownerID},
					}}
				}
				if err := store.Append(event); err != nil {
					t.Fatal(err)
				}
				if resource == "jobs" {
					if err := store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_unmarked", Type: jobstore.JobShell, OwnerSessionID: ownerID, TS: at, StartedAt: &at}); err != nil {
						t.Fatal(err)
					}
				}
				if delegateID == "dlg_unavailable" {
					badPath = filepath.Join(jobmgr.JobsDir(s.stateDir, ownerID), "jobs.jsonl")
					var err error
					intact, err = os.ReadFile(badPath)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(badPath, []byte("{invalid}\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			list := func(params appwire.SessionActivityListParams) ([]string, appwire.SessionActivityPage, error) {
				var owners []string
				if resource == "watches" {
					page, err := s.ListActivityWatches(t.Context(), params)
					for _, row := range page.Watches {
						owners = append(owners, row.ReceiverRef)
					}
					return owners, page.Page, err
				}
				page, err := s.ListActivityJobs(t.Context(), params)
				for _, row := range page.Jobs {
					owners = append(owners, row.OwnerRef)
				}
				return owners, page.Page, err
			}
			params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree, Limit: 1}
			seen := make(map[string]bool)
			var last appwire.SessionActivityPage
			for range 4 {
				owners, page, err := list(params)
				if err != nil {
					t.Fatalf("one unavailable branch parked healthy %s: %v", resource, err)
				}
				for _, owner := range owners {
					if owner != ownerRefs[0] || seen[owner] {
						t.Fatalf("unavailable or duplicate source row: %s", owner)
					}
					seen[owner] = true
				}
				if page.Complete || len(page.Issues) != 1 || page.Issues[0].Ref != ownerRefs[1] || page.Issues[0].Code != "unavailable" {
					t.Fatalf("missing truthful branch issue: %+v", page)
				}
				last = page
				if page.NextCursor == "" {
					break
				}
				if page.NextCursor == params.Cursor {
					t.Fatal("partial collection cursor did not advance")
				}
				params.Cursor = page.NextCursor
			}
			if len(seen) != 1 || last.NextCursor != "" {
				t.Fatalf("healthy branch unreachable: owners=%v page=%+v", seen, last)
			}
			if resource == "jobs" {
				summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref, Scope: params.Scope})
				if err != nil || summary.Jobs.Known {
					t.Fatalf("partial counts claimed authority: %+v error=%v", summary, err)
				}
			}

			if err := os.WriteFile(badPath, intact, 0o600); err != nil {
				t.Fatal(err)
			}
			params.Cursor = ""
			params.Limit = 2
			owners, recovered, err := list(params)
			if err != nil || len(owners) != 2 || owners[0] == owners[1] || !recovered.Complete || len(recovered.Issues) != 0 {
				t.Fatalf("fresh read did not recover repaired branch: owners=%v page=%+v error=%v", owners, recovered, err)
			}
			if resource == "jobs" {
				summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref, Scope: params.Scope})
				if err != nil || !summary.Jobs.Known || summary.Jobs.Total != 2 || summary.Jobs.Active != 2 || len(summary.Issues) != 0 {
					t.Fatalf("recovered eligibility counts remain unknown or include foreground: %+v error=%v", summary, err)
				}
			}
		})
	}
}

func TestSessionActivityFailedScansShareInputBudget(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md")}))
	at := time.Unix(100, 0).UTC()
	for _, id := range []string{"dlg_a_unavailable", "dlg_b_unavailable", "dlg_z_healthy"} {
		owner, store := newSessionActivityChildJournal(t, s, id, at)
		if id == "dlg_z_healthy" {
			if err := store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_healthy", Type: jobstore.JobShell, Background: true, OwnerSessionID: owner, TS: at, StartedAt: &at}); err != nil {
				t.Fatal(err)
			}
		} else {
			// Two terminated malformed records exceed the shared four MiB
			// allowance even though neither scan can accept a cursor.
			if err := os.WriteFile(filepath.Join(jobmgr.JobsDir(s.stateDir, owner), "jobs.jsonl"), []byte(strings.Repeat(" ", 3<<20)+"{invalid}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree}
	for call := range 3 {
		page, err := s.ListActivityJobs(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Page.Issues) != min(call+1, 2) || page.Page.Complete {
			t.Fatalf("failed sources did not share read allowance: call=%d page=%+v", call, page.Page)
		}
		if call < 2 {
			if len(page.Jobs) != 0 || page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor {
				t.Fatalf("failed scan neither yielded nor advanced: call=%d page=%+v", call, page)
			}
		} else if len(page.Jobs) != 1 || page.Jobs[0].JobID != "job_healthy" || page.Page.NextCursor != "" {
			t.Fatalf("healthy source not reachable after bounded failures: %+v", page)
		}
		params.Cursor = page.Page.NextCursor
	}
}

func TestSessionActivityUnavailableBranchInvalidatesWarmCounts(t *testing.T) {
	t.Parallel()
	for _, failure := range []string{"append", "stat"} {
		t.Run(failure, func(t *testing.T) {
			s := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md")}))
			at := time.Unix(100, 0).UTC()
			var badPath string
			for _, id := range []string{"dlg_healthy", "dlg_unavailable"} {
				owner, store := newSessionActivityChildJournal(t, s, id, at)
				if err := store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_equal", Type: jobstore.JobShell, Background: true, OwnerSessionID: owner, TS: at, StartedAt: &at}); err != nil {
					t.Fatal(err)
				}
				if id == "dlg_unavailable" {
					badPath = filepath.Join(jobmgr.JobsDir(s.stateDir, owner), "jobs.jsonl")
				}
			}
			params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Scope: appwire.SessionActivityScopeSubtree}
			warm, err := s.ListActivityJobs(t.Context(), params)
			if err != nil || len(warm.Jobs) != 2 || !warm.Page.Complete {
				t.Fatalf("warm fixture: %+v error=%v", warm, err)
			}
			if failure == "append" {
				intact, err := os.ReadFile(badPath)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(badPath, append(intact, []byte("{invalid}\n")...), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Rename(badPath, badPath+".held"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("jobs.jsonl", badPath); err != nil {
					t.Fatal(err)
				}
			}
			page, err := s.ListActivityJobs(t.Context(), params)
			if err != nil || page.Page.Complete || len(page.Page.Issues) != 1 {
				t.Fatalf("warm source failure was not isolated: %+v error=%v", page, err)
			}
			summary, err := s.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref, Scope: params.Scope})
			if summary.Jobs.Known || summary.Watches.Known {
				t.Fatalf("source failure left trusted cached counts: %+v error=%v", summary, err)
			}
			if err != nil || len(summary.Issues) != 1 || summary.Issues[0].Code != "unavailable" || summary.Issues[0].Ref != page.Page.Issues[0].Ref {
				t.Fatalf("partial summary lost source issue: %+v error=%v", summary, err)
			}
		})
	}
}

func TestSessionActivityCorruptRetainedSourceIsUnavailable(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := "corruptroot"
	savePastActivityMeta(t, stateDir, rootID, "Root")
	path := filepath.Join(jobmgr.JobsDir(stateDir, rootID), "delegates.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{invalid}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	page, err := LoadSessionActivityDelegates(t.Context(), stateDir, rootID, appwire.SessionActivityListParams{Ref: bucketref.RefFor("", rootID)})
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable || page.Page.Complete {
		t.Fatalf("corruption claimed empty success: page=%+v error=%v", page, err)
	}
	childID := "missinglineage"
	savePastActivityMetaWithTreeRevision(t, stateDir, childID, "Child", rootID, 0)
	if _, err = LoadSessionActivitySummary(t.Context(), stateDir, childID, appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", childID)}); !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("unavailable ancestry=%v", err)
	}
}

func TestSessionActivityRecoverableSourceAccess(t *testing.T) {
	t.Parallel()
	for _, resource := range []string{"metadata", "delegates", "jobs"} {
		for _, warm := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/warm=%t", resource, warm), func(t *testing.T) {
				stateDir := t.TempDir()
				id := "accessrecovery"
				savePastActivityMeta(t, stateDir, id, "Root")
				params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id), Limit: 1}
				path := filepath.Join(stateDir, "sessions", id+".meta.json")
				query := func() (int, error) {
					summary, err := LoadSessionActivitySummary(t.Context(), stateDir, id, appwire.SessionActivityReadParams{Ref: params.Ref})
					return len(summary.Context.SessionID), err
				}
				switch resource {
				case "delegates":
					writePastDelegates(t, stateDir, id, pastStableDescriptor(id, "accesschild1", "one"), pastStableDescriptor(id, "accesschild2", "two"))
					path = filepath.Join(jobmgr.JobsDir(stateDir, id), "delegates.jsonl")
					query = func() (int, error) {
						page, err := LoadSessionActivityDelegates(t.Context(), stateDir, id, params)
						if err == nil && params.Cursor == "" {
							params.Cursor = page.Page.NextCursor
						}
						return len(page.Delegates), err
					}
				case "jobs":
					writeActivityJobLogFast(t, stateDir, id, 2)
					path = filepath.Join(jobmgr.JobsDir(stateDir, id), "jobs.jsonl")
					query = func() (int, error) {
						page, err := LoadSessionActivityJobs(t.Context(), stateDir, id, params)
						if err == nil && params.Cursor == "" {
							params.Cursor = page.Page.NextCursor
						}
						return len(page.Jobs), err
					}
				}
				if warm {
					if _, err := query(); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Rename(path, path+".held"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				_, err := query()
				var wire appwire.WireError
				if !errors.As(err, &wire) {
					t.Fatalf("source failure not typed: %v", err)
				}
				data, ok := wire.Data.(appwire.ErrorData)
				if wire.Code != appwire.CodeUnavailable || !ok || data.EvenerErrorInfo != appwire.ErrorActionUnavailable || data.RetryDisposition != appwire.RetryDispositionAutomatic {
					t.Fatalf("recoverable access parked: %+v", wire)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".held", path); err != nil {
					t.Fatal(err)
				}
				if rows, err := query(); err != nil || rows == 0 {
					t.Fatalf("restored source cannot resume same walk: rows=%d err=%v", rows, err)
				}
			})
		}
	}
}

func TestSessionActivityPermanentSourceFailuresStayDistinct(t *testing.T) {
	t.Parallel()
	for _, resource := range []string{"metadata", "delegates", "jobs"} {
		t.Run(resource, func(t *testing.T) {
			dir := t.TempDir()
			id := "permanentsource"
			savePastActivityMeta(t, dir, id, "Root")
			path := filepath.Join(dir, "sessions", id+".meta.json")
			query := func() error {
				_, err := LoadSessionActivitySummary(t.Context(), dir, id, appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id)})
				return err
			}
			switch resource {
			case "delegates":
				path = filepath.Join(jobmgr.JobsDir(dir, id), "delegates.jsonl")
				query = func() error {
					_, err := LoadSessionActivityDelegates(t.Context(), dir, id, appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id)})
					return err
				}
			case "jobs":
				path = filepath.Join(jobmgr.JobsDir(dir, id), "jobs.jsonl")
				query = func() error {
					_, err := LoadSessionActivityJobs(t.Context(), dir, id, appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id)})
					return err
				}
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("{invalid}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := query()
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
				t.Fatalf("corrupt source=%v", err)
			}
			if data, ok := wire.Data.(appwire.ErrorData); !ok || data.RetryDisposition == appwire.RetryDispositionAutomatic {
				t.Fatalf("corrupt data treated as access failure: %+v", wire)
			}
		})
	}
	dir := t.TempDir()
	id := "absentmetadata"
	_, err := LoadSessionActivitySummary(t.Context(), dir, id, appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", id)})
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.ResourceNotFound("").Code {
		t.Fatalf("missing metadata=%v", err)
	}
}

func TestSessionActivityRejectedTailCapturePublicRecovery(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"jobs", "delegates"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			id := "tailstaging"
			savePastActivityMeta(t, dir, id, "Root")
			params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id)}
			path := filepath.Join(jobmgr.JobsDir(dir, id), kind+".jsonl")
			query := func() (int, error) {
				page, err := LoadSessionActivityJobs(t.Context(), dir, id, params)
				return len(page.Jobs), err
			}
			if kind == "jobs" {
				writeActivityJobLogFast(t, dir, id, 2)
			} else {
				writePastDelegates(t, dir, id, pastStableDescriptor(id, "tailchild1", "one"), pastStableDescriptor(id, "tailchild2", "two"))
				query = func() (int, error) {
					page, err := LoadSessionActivityDelegates(t.Context(), dir, id, params)
					return len(page.Delegates), err
				}
			}
			if rows, err := query(); err != nil || rows != 2 {
				t.Fatalf("initial read rows=%d err=%v", rows, err)
			}
			read, err := retainedActivityRead(t.Context(), dir, id, appwire.SessionActivityReadParams{Ref: params.Ref})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if read.index != nil {
					read.index.release()
				}
			}()
			at := time.Unix(1_600_000_000, 0).UTC()
			var source *activityquery.Source
			var accept func() error
			var candidateOffset int64
			if kind == "jobs" {
				index := read.index.Jobs[id]
				store, err := jobstore.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, JobID: "job_later", Type: jobstore.JobShell, Background: true, OwnerSessionID: id, TS: at, StartedAt: &at}); err != nil {
					t.Fatal(err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				cursor := index.Cursor
				pending, complete, err := jobstore.ReadPage(t.Context(), path, &cursor, 4<<20, 2000)
				if err != nil {
					t.Fatal(err)
				}
				source = &index.Source
				candidateOffset = cursor.Journal.Offset
				accept = func() error { return read.index.AcceptJobPage(path, index, cursor, pending, complete) }
			} else {
				store, err := delegatestore.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				event := delegateControllerRunStartedEvent("dlg_tailchild1", 1, delegatestore.TriggerInitial, at)
				event.TS = at
				if _, _, err := store.AppendBatch(read.index.Delegates, []delegatestore.Event{event}); err != nil {
					t.Fatal(err)
				}
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
				cursor := read.index.DelegateCursor
				pending, complete, err := delegatestore.ReadPage(t.Context(), path, &cursor, 4<<20, 2000)
				if err != nil {
					t.Fatal(err)
				}
				source = &read.index.DelegateSource
				candidateOffset = cursor.Journal.Offset
				accept = func() error { return read.index.AcceptDelegatePage(path, cursor, pending, complete) }
			}
			originalOffset := source.Offset
			originalTail := string(source.Tail)
			if candidateOffset <= originalOffset || originalTail == "" {
				t.Fatal("invalid scanner candidate")
			}
			if err := os.Rename(path, path+".held"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			captureErr := accept()
			var wire appwire.WireError
			if !errors.As(captureErr, &wire) || wire.Data.(appwire.ErrorData).RetryDisposition != appwire.RetryDispositionAutomatic {
				t.Fatalf("capture error=%v", captureErr)
			}
			if source.Offset != originalOffset || string(source.Tail) != originalTail {
				t.Fatalf("rejected source pairing changed: %+v", source)
			}
			if kind == "jobs" {
				index := read.index.Jobs[id]
				if index.Cursor.Journal.Offset != originalOffset || len(index.Pending) != 0 {
					t.Fatal("rejected job scanner state committed")
				}
			} else if read.index.DelegateCursor.Journal.Offset != originalOffset || len(read.index.DelegatePending) != 0 {
				t.Fatal("rejected delegate scanner state committed")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".held", path); err != nil {
				t.Fatal(err)
			}
			read.index.release()
			read.index = nil
			wantRows := 3
			if kind == "delegates" {
				wantRows = 2
			}
			if rows, err := query(); err != nil || rows != wantRows {
				t.Fatalf("public recovery rows=%d err=%v", rows, err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			rewrite := strings.ReplaceAll(string(raw), "12:26:40Z", "12:26:41Z")
			if rewrite == string(raw) || len(rewrite) != len(raw) {
				t.Fatal("invalid changed tail")
			}
			if err := os.WriteFile(path, []byte(rewrite), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = query()
			if !errors.As(err, &wire) || wire.Data.(appwire.ErrorData).EvenerErrorInfo != appwire.ErrorSessionActivityCursorStale {
				t.Fatalf("changed tail accepted after recovery: %v", err)
			}
		})
	}
}

func TestSessionActivityPausedAppendRemainsRecoverable(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"jobs", "delegates"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			id := "pausedappend"
			savePastActivityMeta(t, dir, id, "Root")
			params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id)}
			path := filepath.Join(jobmgr.JobsDir(dir, id), kind+".jsonl")
			var raw []byte
			at := time.Unix(1_600_000_000, 0).UTC()
			query := func() (int, string, appwire.SessionActivityPage, error) {
				page, err := LoadSessionActivityJobs(t.Context(), dir, id, params)
				status := ""
				if len(page.Jobs) > 0 {
					status = page.Jobs[0].Status
				}
				return len(page.Jobs), status, page.Page, err
			}
			if kind == "jobs" {
				writeActivityJobLogFast(t, dir, id, 1)
				raw, _ = json.Marshal(jobstore.Event{Kind: jobstore.EventJobFinished, Seq: 2, JobID: "job_000000", Status: jobstore.StatusCommandExitedNonzero, TerminalGen: "failure", TS: at})
			} else {
				writePastDelegates(t, dir, id, pastStableDescriptor(id, "childpaused", "one"))
				event := delegateControllerRunStartedEvent("dlg_paused", 1, delegatestore.TriggerInitial, at)
				event.Seq = 2
				event.TS = at
				raw, _ = json.Marshal(struct {
					Events []delegatestore.Event `json:"events"`
				}{[]delegatestore.Event{event}})
				query = func() (int, string, appwire.SessionActivityPage, error) {
					page, err := LoadSessionActivityDelegates(t.Context(), dir, id, params)
					phase := ""
					if len(page.Delegates) > 0 {
						phase = page.Delegates[0].Phase
					}
					return len(page.Delegates), phase, page.Page, err
				}
			}
			raw = append(raw, '\n')
			if rows, _, _, err := query(); err != nil || rows != 1 {
				t.Fatalf("initial admission rows=%d err=%v", rows, err)
			}
			appendBytes := func(data []byte) {
				t.Helper()
				file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := file.Write(data); err != nil {
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			}
			half := len(raw) / 2
			appendBytes(raw[:half])
			rows, _, progress, err := query()
			if err != nil || rows != 0 || progress.Complete || progress.NextCursor == "" {
				t.Fatalf("incomplete prefix published: rows=%d page=%+v err=%v", rows, progress, err)
			}
			params.Cursor = progress.NextCursor
			_, _, _, err = query()
			var wire appwire.WireError
			if !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable || wire.Data.(appwire.ErrorData).RetryDisposition != appwire.RetryDispositionAutomatic {
				t.Fatalf("paused append parked: %v", err)
			}
			appendBytes(raw[half:])
			rows, status, finished, err := query()
			want := string(jobstore.StatusCommandExitedNonzero)
			if kind == "delegates" {
				want = "running"
			}
			if err != nil || rows != 1 || status != want || !finished.Complete {
				t.Fatalf("completed append cannot resume existing admission: rows=%d status=%s page=%+v err=%v", rows, status, finished, err)
			}
		})
	}
}

// adoptDescendant tracks child as a live direct subagent of parent.
func adoptDescendant(parent, child *Session) {
	parent.subagents.track(&subagent{id: child.ID(), sess: child, status: SubagentRunning})
}

// journalJob appends a start record for jobID to jm's store, owned by owner and
// parented to parentJobID.
func journalJob(t *testing.T, jm *jobmgr.Manager, jobID, ownerSessionID, parentJobID string, at time.Time) {
	t.Helper()
	if err := jm.Store().Append(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell,
		OwnerSessionID: ownerSessionID, VisibleToSession: jm.SessionID(), ParentJobID: parentJobID, StartedAt: &at,
	}); err != nil {
		t.Fatal(err)
	}
}

// runLiveJob puts jobID in jm's running set with a signal counter.
func runLiveJob(jm *jobmgr.Manager, jobID, parentJobID string) *int {
	signals := new(int)
	run := job.NewRun(&jobstore.JobRecord{JobID: jobID, Type: jobstore.JobShell, Status: jobstore.StatusRunning, ParentJobID: parentJobID}, nil, func() { *signals++ })
	run.DurableStarted = true
	jm.TestStageRun(run)
	return signals
}

func listedJobIDs(jobs []jobListEntry) []string {
	var ids []string
	for _, job := range jobs {
		ids = append(ids, job.JobID)
	}
	return ids
}

// The descendant walk orders every store's jobs newest first, pages the merged
// list, and reports the full count and each job's depth.
func TestWalkDescendantJobsOrdersAndPagesAcrossTheTree(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	t0 := agenttest.ClockStart()
	journalJob(t, root.jobManager, "root_old", root.ID(), "", t0)
	journalJob(t, root.jobManager, "root_new", root.ID(), "", t0.Add(time.Second))
	journalJob(t, child.jobManager, "child_newest", child.ID(), "", t0.Add(2*time.Second))

	for _, tc := range []struct {
		name   string
		filter jobview.Filter
		want   []string
	}{
		{name: "all", want: []string{"child_newest", "root_new", "root_old"}},
		{name: "limit", filter: jobview.Filter{Limit: 2}, want: []string{"child_newest", "root_new"}},
		{name: "offset_and_limit", filter: jobview.Filter{Offset: 1, Limit: 1}, want: []string{"root_new"}},
		{name: "offset_past_end", filter: jobview.Filter{Offset: 9}, want: nil},
	} {
		jobs, total, err := root.walkDescendantJobs(tc.filter)
		if err != nil || total != 3 || !slices.Equal(listedJobIDs(jobs), tc.want) {
			t.Fatalf("%s: walk = %v of %d, %v; want %v of 3", tc.name, listedJobIDs(jobs), total, err, tc.want)
		}
	}
	jobs, _, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if jobs[0].Depth != 1 || jobs[0].OwnerSessionID != child.ID() || jobs[1].Depth != 0 {
		t.Fatalf("walk rows = %+v, want the child's job at depth 1 and the caller's at depth 0", jobs)
	}
}

// A job both the caller and a live child hold shows once, as the child's own
// record at the child's depth, not as the caller's forwarded copy.
func TestWalkDescendantJobsPrefersTheOwnersRecordOverForwardedCopy(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	journalJob(t, root.jobManager, "shared", child.ID(), "parent_job", agenttest.ClockStart())
	journalJob(t, child.jobManager, "shared", child.ID(), "parent_job", agenttest.ClockStart())

	jobs, total, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil || total != 1 || len(jobs) != 1 || jobs[0].Depth != 1 || jobs[0].OwnerSessionID != child.ID() {
		t.Fatalf("walk = %+v of %d, %v; want one row at depth 1 owned by the child", jobs, total, err)
	}
}

// A job forwarded into every ancestor's journal shows once, as the owner's own
// record at the owner's depth, whichever ancestor is read first.
func TestWalkDescendantJobsKeepsOneRowForAJobForwardedThroughSeveralLevels(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	grandchild := newSession(t)
	adoptDescendant(root, child)
	adoptDescendant(child, grandchild)
	for _, jm := range []*jobmgr.Manager{root.jobManager, child.jobManager, grandchild.jobManager} {
		journalJob(t, jm, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
	}

	jobs, total, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil || total != 1 || len(jobs) != 1 || jobs[0].Depth != 2 || jobs[0].OwnerSessionID != grandchild.ID() {
		t.Fatalf("walk = %+v of %d, %v; want one row at depth 2 owned by the grandchild", jobs, total, err)
	}
}

// A caller with no job manager cannot list at all.
func TestWalkDescendantJobsRefusesASessionWithoutAJobManager(t *testing.T) {
	t.Parallel()
	if jobs, _, err := (&Session{}).walkDescendantJobs(jobview.Filter{}); err == nil || jobs != nil {
		t.Fatalf("walk without a job manager = %v, %v; want an error and no rows", jobs, err)
	}
}

// The caller's own store failing is an error, not an empty list. A descendant
// that cannot be read, is closed, or has no job manager is skipped while the
// rest of the tree is still listed, and a dead descendant's forwarded copy in
// the caller's store survives.
func TestWalkDescendantJobsSurfacesOwnStoreFaultAndSkipsUnreadableDescendants(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	journalJob(t, root.jobManager, "root_job", root.ID(), "", agenttest.ClockStart())

	unreadable := newSession(t)
	adoptDescendant(root, unreadable)
	journalJob(t, unreadable.jobManager, "unreadable_job", unreadable.ID(), "", agenttest.ClockStart())
	if err := unreadable.jobManager.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}
	closed := newSession(t)
	root.subagents.track(&subagent{id: closed.ID(), sess: closed, closed: true})
	journalJob(t, closed.jobManager, "closed_job", closed.ID(), "", agenttest.ClockStart())
	root.subagents.track(&subagent{id: "bare", sess: &Session{}})
	t.Cleanup(func() {
		// A session with no runtime cannot be torn down with the tree.
		root.subagents.mu.Lock()
		root.subagents.children.Remove("bare")
		root.subagents.mu.Unlock()
	})
	journalJob(t, root.jobManager, "dead_descendant_copy", "gone_session", "parent_job", agenttest.ClockStart().Add(-time.Second))

	jobs, total, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil || total != 2 || !slices.Equal(listedJobIDs(jobs), []string{"root_job", "dead_descendant_copy"}) {
		t.Fatalf("walk = %v of %d, %v; want the caller's job and the dead descendant's forwarded copy", listedJobIDs(jobs), total, err)
	}

	if err := root.jobManager.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if jobs, _, err := root.walkDescendantJobs(jobview.Filter{}); !errors.Is(err, jobstore.ErrStoreClosed) || jobs != nil {
		t.Fatalf("walk with the caller's store closed = %v, %v; want ErrStoreClosed and no rows", jobs, err)
	}
}

// A job owned two levels down is found through the live tree, with its owner
// and the owner's direct parent; a job nowhere in the tree is not.
func TestResolveDescendantJobOwnerFindsTheOwnerAtAnyDepth(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	grandchild := newSession(t)
	adoptDescendant(root, child)
	adoptDescendant(child, grandchild)
	journalJob(t, child.jobManager, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
	journalJob(t, grandchild.jobManager, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())

	jm, owner, parent, rec, ok := root.resolveDescendantJobOwner("deep")
	if !ok || jm != grandchild.jobManager || owner != grandchild || parent != child || rec == nil || rec.OwnerSessionID != grandchild.ID() {
		t.Fatalf("resolve = (%p, %p, %p, %+v, %v), want the grandchild as owner under the child", jm, owner, parent, rec, ok)
	}
	if _, _, _, _, ok := root.resolveDescendantJobOwner("not-in-tree"); ok {
		t.Fatal("resolved an owner for a job that is nowhere in the tree")
	}

	greatGrandchild := newSession(t)
	adoptDescendant(grandchild, greatGrandchild)
	journalJob(t, grandchild.jobManager, "deeper", greatGrandchild.ID(), "delegate_job", agenttest.ClockStart())
	journalJob(t, greatGrandchild.jobManager, "deeper", greatGrandchild.ID(), "delegate_job", agenttest.ClockStart())
	jm, owner, parent, _, ok = root.resolveDescendantJobOwner("deeper")
	if !ok || jm != greatGrandchild.jobManager || owner != greatGrandchild || parent != grandchild {
		t.Fatalf("resolve three levels down = (%p, %p, %p, %v), want the great-grandchild as owner under the grandchild", jm, owner, parent, ok)
	}
}

// A job owned below a direct child cannot be stopped by the caller, and nothing
// is signalled; the caller's direct child can still stop it.
func TestStopNestedOrLocalRefusesNonDirectDescendantJob(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	grandchild := newSession(t)
	adoptDescendant(root, child)
	adoptDescendant(child, grandchild)
	journalJob(t, child.jobManager, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
	journalJob(t, grandchild.jobManager, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
	signals := runLiveJob(grandchild.jobManager, "deep", "delegate_job")

	if rec, err := root.stopNestedOrLocal("deep"); err == nil {
		t.Fatalf("root stopped a job two levels down: %+v", rec)
	}
	if *signals != 0 {
		t.Fatalf("refused stop still signalled the job %d times", *signals)
	}
	if err := root.notControllableDescendantError("deep"); err == nil {
		t.Fatal("no refusal guidance for a job below a direct child")
	}
	if err := root.notControllableDescendantError("not-in-tree"); err != nil {
		t.Fatalf("refusal guidance for a job outside the tree: %v", err)
	}

	rec, err := child.stopNestedOrLocal("deep")
	if err != nil || rec.Status != jobstore.StatusCancelled || *signals != 1 {
		t.Fatalf("direct parent stop = (%+v, %v) after %d signals, want cancelled after 1", rec, err, *signals)
	}
}

// Stopping a job whose owner runtime is gone reports the job's recorded outcome
// if it already finished, and is refused, signalling nothing, if it was running.
func TestStopNestedOrLocalWithOwnerRuntimeGone(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	journalJob(t, s.jobManager, "finished_elsewhere", "gone_session", "parent_job", agenttest.ClockStart())
	ended := agenttest.ClockStart()
	if err := s.jobManager.Store().Append(jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: "finished_elsewhere", Status: jobstore.StatusCompleted, EndedAt: &ended, TerminalGen: "tg"}); err != nil {
		t.Fatal(err)
	}
	journalJob(t, s.jobManager, "running_elsewhere", "gone_session", "parent_job", agenttest.ClockStart())

	rec, err := s.stopNestedOrLocal("finished_elsewhere")
	if err != nil || rec.Status != jobstore.StatusCompleted {
		t.Fatalf("stop of a finished job = (%+v, %v), want its completed record", rec, err)
	}
	if rec, err := s.stopNestedOrLocal("running_elsewhere"); err == nil {
		t.Fatalf("stopped a job whose owner runtime is gone: %+v", rec)
	}
}

// Stopping a parent shell's children stops the ones a live session owns, reports
// the ones it cannot reach, and leaves finished children and other parents'
// children alone.
func TestStopChildrenStopsReachableChildrenAndReportsTheRest(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	const parent = "parent_shell"
	at := agenttest.ClockStart()

	journalJob(t, root.jobManager, "reachable", child.ID(), parent, at)
	journalJob(t, child.jobManager, "reachable", child.ID(), parent, at)
	reachableSignals := runLiveJob(child.jobManager, "reachable", parent)
	journalJob(t, root.jobManager, "orphaned", "gone_session", parent, at)
	journalJob(t, root.jobManager, "other_parent", root.ID(), "other_shell", at)
	otherSignals := runLiveJob(root.jobManager, "other_parent", "other_shell")
	journalJob(t, root.jobManager, "already_done", root.ID(), parent, at)
	if err := root.jobManager.Store().Append(jobstore.Event{Kind: jobstore.EventJobFinished, TS: at, JobID: "already_done", Status: jobstore.StatusCompleted, EndedAt: &at, TerminalGen: "tg"}); err != nil {
		t.Fatal(err)
	}

	stopped, err := root.stopChildren(parent)
	if err == nil {
		t.Fatal("stopChildren hid the child it could not reach")
	}
	if len(stopped) != 1 || stopped[0].JobID != "reachable" || stopped[0].Status != jobstore.StatusCancelled {
		t.Fatalf("stopped = %+v, want only the reachable child, cancelled", stopped)
	}
	if *reachableSignals != 1 || *otherSignals != 0 {
		t.Fatalf("signals reachable=%d other_parent=%d, want 1 and 0", *reachableSignals, *otherSignals)
	}
	if rec, err := root.jobManager.LoadStoredJob("already_done"); err != nil || rec == nil || rec.Status != jobstore.StatusCompleted {
		t.Fatalf("finished child = %+v, %v, want it left completed", rec, err)
	}

	if err := root.jobManager.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if stopped, err := root.stopChildren(parent); !errors.Is(err, jobstore.ErrStoreClosed) || stopped != nil {
		t.Fatalf("stopChildren on a closed store = (%v, %v), want ErrStoreClosed", stopped, err)
	}
}

// Stopping a parent's children with none recorded reports an empty result.
// With two live local children of the parent, both are cancelled and signalled,
// and the exact result records carry the parent's reason and job id.
func TestCovStopChildren(t *testing.T) {
	t.Parallel()
	s := newSession(t)

	stopped, err := s.stopChildren("parent_nonexistent")
	if err != nil {
		t.Fatalf("stopChildren with no children: %v", err)
	}
	if stopped != nil {
		t.Fatalf("no children should yield nil, got %+v", stopped)
	}

	const parent = "parent_job_1"
	at := agenttest.ClockStart()
	journalJob(t, s.jobManager, "child_1", s.ID(), parent, at)
	child1Signals := runLiveJob(s.jobManager, "child_1", parent)
	journalJob(t, s.jobManager, "child_2", s.ID(), parent, at)
	child2Signals := runLiveJob(s.jobManager, "child_2", parent)

	stopped, err = s.stopChildren(parent)
	if err != nil {
		t.Fatalf("stopChildren: %v", err)
	}
	if len(stopped) != 2 {
		t.Fatalf("want 2 stopped, got %d", len(stopped))
	}
	stoppedByID := make(map[string]*jobstore.JobRecord, len(stopped))
	for _, rec := range stopped {
		stoppedByID[rec.JobID] = rec
	}
	for _, id := range []string{"child_1", "child_2"} {
		got := stoppedByID[id]
		if got == nil || got.Status != jobstore.StatusCancelled || got.Reason != "stopped_by_parent" || got.ParentJobID != parent {
			t.Fatalf("stopped child %s = %+v, want parent-cancelled child of %s", id, got, parent)
		}
	}
	if *child1Signals != 1 || *child2Signals != 1 {
		t.Fatalf("signals child_1=%d child_2=%d, want 1 each", *child1Signals, *child2Signals)
	}
}

// Stopping a parent's children with no job manager reports an error and no
// stopped records.
func TestCovStopChildren_NoJobManager(t *testing.T) {
	t.Parallel()
	s := &Session{}
	stopped, err := s.stopChildren("parent_1")
	if err == nil {
		t.Fatal("nil job manager should return error")
	}
	if stopped != nil {
		t.Fatal("nil job manager should return nil stopped")
	}
}

// A job record in the caller's journal routes to a child's job manager only
// when that child is live, still owns the job, and (for a delegate's job) is
// that delegate; every other case falls back to the record alone.
func TestOwnerJobManagerForRoutesOnlyToTheLiveOwningChild(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	live := newSession(t)
	adoptDescendant(root, live)
	live.owningDelegateID = "dlg_live"
	closed := newSession(t)
	root.subagents.track(&subagent{id: closed.ID(), sess: closed, closed: true})
	storeClosed := newSession(t)
	adoptDescendant(root, storeClosed)

	at := agenttest.ClockStart()
	journal := func(jobID, owner, parentJob, parentDelegate string) {
		t.Helper()
		if err := root.jobManager.Store().Append(jobstore.Event{
			Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell,
			OwnerSessionID: owner, VisibleToSession: root.ID(), ParentJobID: parentJob, ParentDelegateID: parentDelegate, StartedAt: &at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, child := range []*Session{live, closed, storeClosed} {
		journalJob(t, child.jobManager, "job_"+child.ID(), child.ID(), "parent_job", at)
		journal("job_"+child.ID(), child.ID(), "parent_job", "")
	}
	if err := storeClosed.jobManager.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}
	journal("job_own", root.ID(), "parent_job", "")
	journal("job_unparented", live.ID(), "", "")
	journal("job_ownerless", "", "parent_job", "")
	journal("job_stranger", "stranger_session", "parent_job", "")
	journalJob(t, live.jobManager, "job_delegate_match", live.ID(), "", at)
	journal("job_delegate_match", live.ID(), "", "dlg_live")
	journalJob(t, live.jobManager, "job_delegate_mismatch", live.ID(), "", at)
	journal("job_delegate_mismatch", live.ID(), "", "dlg_other")

	for _, tc := range []struct {
		jobID     string
		wantOwner *jobmgr.Manager
		wantRec   bool
	}{
		{jobID: "job_" + live.ID(), wantOwner: live.jobManager, wantRec: true},
		{jobID: "job_delegate_match", wantOwner: live.jobManager, wantRec: true},
		{jobID: "job_delegate_mismatch", wantRec: true},
		{jobID: "job_" + closed.ID(), wantRec: true},
		{jobID: "job_" + storeClosed.ID(), wantRec: true},
		{jobID: "job_own", wantRec: true},
		{jobID: "job_unparented", wantRec: true},
		{jobID: "job_ownerless", wantRec: true},
		{jobID: "job_stranger", wantRec: true},
		{jobID: "job_unknown"},
	} {
		owner, rec := root.ownerJobManagerFor(tc.jobID)
		if owner != tc.wantOwner || (rec != nil) != tc.wantRec {
			t.Fatalf("%s: ownerJobManagerFor = (%p, %v), want owner %p and record %v", tc.jobID, owner, rec != nil, tc.wantOwner, tc.wantRec)
		}
	}

	if err := root.jobManager.CloseStoreOnly(); err != nil {
		t.Fatal(err)
	}
	if owner, rec := root.ownerJobManagerFor("job_" + live.ID()); owner != nil || rec != nil {
		t.Fatalf("closed caller store: ownerJobManagerFor = (%p, %v), want nil nil", owner, rec != nil)
	}
}

func TestStopDelegateSubtreeReachesThroughIdleChild(t *testing.T) {
	t.Parallel()
	root, child, grandchild := newSession(t), newSession(t), newSession(t)
	adoptDescendant(root, child)
	adoptDescendant(child, grandchild)
	jobID, release := startControlledBackgroundShell(t, grandchild, "printf running")
	stopped, receipts, err := root.stopDelegateSubtreeWithReceipts(child)
	if err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 1 || stopped[0].JobID != jobID || stopped[0].Status != jobstore.StatusCancelled || len(receipts) != 1 {
		t.Fatalf("stopped = %+v receipts = %d, want the grandchild job %s", stopped, len(receipts), jobID)
	}
	release()
	if err := receipts[0].Wait(); err != nil {
		t.Fatalf("waiting for the grandchild stop: %v", err)
	}
}

// A job a direct child owns, that the caller's own journal does not hold, is
// not the caller's to stop: the stop is refused and nothing is signalled.
func TestStopNestedOrLocalRefusesDirectChildJobMissingFromCallerJournal(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	journalJob(t, child.jobManager, "child_only", child.ID(), "delegate_job", agenttest.ClockStart())
	signals := runLiveJob(child.jobManager, "child_only", "delegate_job")

	if rec, err := root.stopNestedOrLocal("child_only"); err == nil {
		t.Fatalf("stopped a job the caller's journal does not hold: %+v", rec)
	}
	if *signals != 0 {
		t.Fatalf("refused stop still signalled the job %d times", *signals)
	}
}

// A job whose owner is gone survives only as forwarded copies; the walk shows
// the copy from the shallowest store once.
func TestWalkDescendantJobsShowsAGoneOwnersJobOnceAtTheShallowestCopy(t *testing.T) {
	t.Parallel()
	root := newSession(t)
	child := newSession(t)
	adoptDescendant(root, child)
	journalJob(t, root.jobManager, "orphan", "gone_session", "delegate_job", agenttest.ClockStart())
	journalJob(t, child.jobManager, "orphan", "gone_session", "delegate_job", agenttest.ClockStart())

	jobs, total, err := root.walkDescendantJobs(jobview.Filter{})
	if err != nil || total != 1 || len(jobs) != 1 || jobs[0].Depth != 0 {
		t.Fatalf("walk = %+v of %d, %v; want one row at depth 0", jobs, total, err)
	}
}

// A job below a direct child that the caller's own journal also holds as a
// forwarded copy is not the caller's to stop either, whether or not the direct
// child is a delegate, and a finished one reports its recorded outcome.
func TestStopNestedOrLocalRefusesForwardedCopyOfDeeperJob(t *testing.T) {
	t.Parallel()
	for name, delegateID := range map[string]string{"plain_child": "", "delegate_child": "dlg_child"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := newSession(t)
			child := newSession(t)
			grandchild := newSession(t)
			adoptDescendant(root, child)
			adoptDescendant(child, grandchild)
			child.owningDelegateID = delegateID
			for _, jm := range []*jobmgr.Manager{root.jobManager, child.jobManager, grandchild.jobManager} {
				journalJob(t, jm, "deep", grandchild.ID(), "delegate_job", agenttest.ClockStart())
			}
			signals := runLiveJob(grandchild.jobManager, "deep", "delegate_job")

			if rec, err := root.stopNestedOrLocal("deep"); err == nil {
				t.Fatalf("root stopped a job two levels down: %+v", rec)
			}
			if *signals != 0 {
				t.Fatalf("refused stop still signalled the job %d times", *signals)
			}
		})
	}
}
