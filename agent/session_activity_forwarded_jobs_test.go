package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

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

			rootRef, childRef := encodeRef("", s.ID()), encodeRef("", child)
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
