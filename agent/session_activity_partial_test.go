package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/activityquery"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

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
					badPath = filepath.Join(jobsDir(s.stateDir, ownerID), "jobs.jsonl")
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
			if err := os.WriteFile(filepath.Join(jobsDir(s.stateDir, owner), "jobs.jsonl"), []byte(strings.Repeat(" ", 3<<20)+"{invalid}\n"), 0o600); err != nil {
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
					badPath = filepath.Join(jobsDir(s.stateDir, owner), "jobs.jsonl")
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
	path := filepath.Join(jobsDir(stateDir, rootID), "delegates.jsonl")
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
					path = filepath.Join(jobsDir(stateDir, id), "delegates.jsonl")
					query = func() (int, error) {
						page, err := LoadSessionActivityDelegates(t.Context(), stateDir, id, params)
						if err == nil && params.Cursor == "" {
							params.Cursor = page.Page.NextCursor
						}
						return len(page.Delegates), err
					}
				case "jobs":
					writeActivityJobLogFast(t, stateDir, id, 2)
					path = filepath.Join(jobsDir(stateDir, id), "jobs.jsonl")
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
				path = filepath.Join(jobsDir(dir, id), "delegates.jsonl")
				query = func() error {
					_, err := LoadSessionActivityDelegates(t.Context(), dir, id, appwire.SessionActivityListParams{Ref: bucketref.RefFor("", id)})
					return err
				}
			case "jobs":
				path = filepath.Join(jobsDir(dir, id), "jobs.jsonl")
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
			path := filepath.Join(jobsDir(dir, id), kind+".jsonl")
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
			path := filepath.Join(jobsDir(dir, id), kind+".jsonl")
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
