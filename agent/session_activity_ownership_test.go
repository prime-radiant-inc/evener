package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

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

func newSessionActivityChildJournal(t *testing.T, s *Session, delegateID string, at time.Time) (string, *jobstore.Store) {
	t.Helper()
	return newSessionActivityNestedJournal(t, s, delegateID, "", at)
}

// newSessionActivityNestedJournal admits delegateID under parentID, or under the
// root when parentID is empty, and opens its session's job journal.
func newSessionActivityNestedJournal(t *testing.T, s *Session, delegateID, parentID string, at time.Time) (string, *jobstore.Store) {
	t.Helper()
	descriptor := stableToolDescriptor(s, delegateID, parentID)
	controller := s.delegateController
	controller.mu.Lock()
	_, err := controller.appendLocked(delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: delegateID, TS: at, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}})
	controller.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	dir := jobsDir(s.stateDir, descriptor.ChildSessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := jobstore.Open(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return descriptor.ChildSessionID, store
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
