package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/activitybound"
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

func TestSessionActivityReportCaptureBudgetPreservesPageContinuation(t *testing.T) {
	s := newActivitySession(t, "no-AGENTS.md")
	const count = 200
	at := time.Unix(100, 0).UTC()
	message := json.RawMessage(`"` + strings.Repeat(`\ud83d\ude00`, 5000) + `"`)
	packet := &delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message}
	for i := range count {
		id := fmt.Sprintf("dlg_report_budget_%03d", i)
		descriptor := stableToolDescriptor(s, id, "")
		// Wide facts force response admission to exclude a later captured row.
		descriptor.Description = strings.Repeat("😀", activityMaxDelegateProseRunes)
		descriptor.Task = descriptor.Description
		started := at.Add(time.Duration(i) * time.Second)
		s.delegateController.mu.Lock()
		_, err := s.delegateController.appendLocked(
			delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: descriptor}},
			delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, started),
			delegateRunFinishedEvent(delegateLease{delegateID: id, generation: 1}, delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", started.Add(time.Second), delegateDeliveryID(id, 1), packet),
		)
		s.delegateController.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Limit: count}
	read, err := s.activityRead(t.Context(), appwire.SessionActivityReadParams{Ref: params.Ref})
	if err != nil {
		t.Fatal(err)
	}
	token, walk, err := read.index.Token(params, appwire.SessionActivityResourceDelegates, s.ID(), activityMaxTokenBytes)
	if err != nil {
		read.index.release()
		t.Fatal(err)
	}
	candidates, complete, err := read.captureDelegateCandidates(t.Context(), params, token, walk)
	read.index.release()
	if err != nil {
		t.Fatal(err)
	}
	// Every report fills the entire prefix. Capture stops at the first row
	// that reaches the byte allowance, before response admission trims it.
	const window = activitybound.MaxReportPreviewBytes
	const wantCandidates = (activityquery.PageBytes + window - 1) / window
	if complete || len(candidates) != wantCandidates {
		t.Fatalf("capture complete=%v candidates=%d, want %d", complete, len(candidates), wantCandidates)
	}
	seen := make(map[string]bool)
	for pages := 0; pages <= count; pages++ {
		page, err := s.ListActivityDelegates(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(page)
		if err != nil || len(encoded) > activityquery.PageBytes {
			t.Fatalf("page bytes=%d error=%v", len(encoded), err)
		}
		if pages == 0 && len(page.Delegates) >= len(candidates) {
			t.Fatal("fixture did not exercise later captured-row response exclusion")
		}
		for _, row := range page.Delegates {
			if seen[row.DelegateID] {
				t.Fatalf("duplicate delegate %s", row.DelegateID)
			}
			seen[row.DelegateID] = true
			if row.RunGeneration != 1 || row.ReportPreview != strings.Repeat("😀", activityMaxDelegateProseRunes-1)+"…" || !row.ReportPreviewTruncated {
				t.Fatalf("lost settled report facts for %s", row.DelegateID)
			}
		}
		if page.Page.Complete {
			if len(seen) != count {
				t.Fatalf("terminal page retained %d of %d delegates", len(seen), count)
			}
			return
		}
		if page.Page.NextCursor == "" || page.Page.NextCursor == params.Cursor {
			t.Fatal("report-budget page did not advance its opaque cursor")
		}
		params.Cursor = page.Page.NextCursor
	}
	t.Fatal("delegate walk did not reach completion")
}

func TestSessionActivityReportPreviewPreservesPageMembership(t *testing.T) {
	t.Parallel()
	s := newActivitySession(t, "no-personal-AGENTS.md")
	at := time.Unix(100, 0).UTC()
	report := strings.Repeat("\x01", activityMaxDelegateProseRunes+1)
	message, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message}
	for i := range 50 {
		id := fmt.Sprintf("dlg_report_%02d", i)
		descriptor := stableToolDescriptor(s, id, "")
		seedStableReadonlyFinish(t, s, id, descriptor, at, delegateFinish{outcome: delegatestore.OutcomeCompleted, disposition: delegatestore.DispositionReported, endedAt: at.Add(time.Second), packet: &packet}, true)
	}
	params := appwire.SessionActivityListParams{Ref: bucketref.RefFor("", s.ID()), Limit: 200}
	seen := make(map[string]bool)
	complete := false
	for pageNumber := range 10 {
		page, err := s.ListActivityDelegates(t.Context(), params)
		if err != nil {
			t.Fatal(err)
		}
		if pageNumber == 0 && (page.Page.Complete || len(page.Delegates) == 0 || len(page.Delegates) >= 50) {
			t.Fatalf("byte admission must retain excluded candidates for continuation: rows=%d complete=%v", len(page.Delegates), page.Page.Complete)
		}
		encoded, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) > activityquery.PageBytes {
			t.Fatalf("page bytes=%d exceeds cap", len(encoded))
		}
		for _, row := range page.Delegates {
			if seen[row.DelegateID] || row.ReportPreview == "" || !row.ReportPreviewTruncated {
				t.Fatalf("lost bounded report or duplicated row: %+v", row)
			}
			seen[row.DelegateID] = true
		}
		if page.Page.Complete {
			complete = true
			break
		}
		if page.Page.NextCursor == "" || params.Cursor == page.Page.NextCursor {
			t.Fatal("page did not advance")
		}
		params.Cursor = page.Page.NextCursor
	}
	if !complete || len(seen) != 50 {
		t.Fatalf("page membership=%d complete=%v", len(seen), complete)
	}
}
