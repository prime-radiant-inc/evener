package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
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
				if err := os.MkdirAll(jobsDir(stateDir, root), 0o700); err != nil {
					t.Fatal(err)
				}
				store, err := jobstore.Open(filepath.Join(jobsDir(stateDir, root), "jobs.jsonl"))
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
	path := filepath.Join(jobsDir(stateDir, root), "delegates.jsonl")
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
	dir := jobsDir(stateDir, id)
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
		dir := jobsDir(s.stateDir, descriptor.ChildSessionID)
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
	dir := jobsDir(stateDir, rootID)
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
