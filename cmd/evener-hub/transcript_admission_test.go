//go:build unix

package hub

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/llm"
)

func TestTranscriptAdmissionDelete(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
	}{
		{"session", 1}, {"project", 2}, {"resume", 2}, {"cancel", 2}, {"new member", 2}, {"missing history", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ids := slices.Clone(projectDeleteCanonicalSessionIDs[:tc.count])
				f := newProjectDeleteFixtureWithOptions(t, projectDeleteFixtureOptions{
					stateInProject: true, hubStateRoot: true, memoryPast: true, noStores: true,
				}, ids...)
				if tc.name == "resume" {
					var targets []hubcore.DeletionTarget
					for _, id := range ids {
						targets = append(targets, hubcore.DeletionTarget{Ref: localAppRef(id), ThreadID: id})
					}
					if _, err := f.web.cfg.DeletionStore.BeginProject(f.project.ID, targets, true); err != nil {
						t.Fatal(err)
					}
				}
				last := ids[len(ids)-1]
				if tc.name == "missing history" {
					if err := os.Remove(schema.SessionTranscriptPath(f.stateDir, last)); err != nil {
						t.Fatal(err)
					}
				}
				unlock, err := schema.TryPublishTranscript(f.stateDir, last)
				if err != nil {
					t.Fatal(err)
				}
				release := sync.OnceFunc(unlock)
				defer release()
				lockPath := filepath.Join(schema.SessionsDir(f.stateDir), "."+last+".history-lock")
				original, err := os.Lstat(lockPath)
				if err != nil {
					t.Fatal(err)
				}
				publisher, err := llm.NewSessionAPILogger(f.stateDir)
				if err != nil {
					t.Fatal(err)
				}
				defer publisher.Close()
				if err := publisher.ReserveSession(last); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				type result struct {
					deleted []string
					skipped int
					err     error
				}
				done := make(chan result, 1)
				go func() {
					if tc.name == "session" {
						res, err := f.web.sessionDelete(ctx, appwire.SessionDeleteParams{Ref: localAppRef(last)})
						done <- result{res.Deleted, len(res.Skipped), err}
						return
					}
					res, err := f.web.projectDelete(ctx, appwire.ProjectDeleteParams{Key: f.project.ID, WorkingDir: f.project.CanonicalPath})
					done <- result{res.Deleted, len(res.Skipped), err}
				}()
				synctest.Wait()
				select {
				case got := <-done:
					t.Fatalf("request returned during publication: %+v", got)
				default:
				}
				for _, id := range ids {
					lock := f.web.lockForSession(id)
					if !lock.TryLock() {
						t.Fatalf("holding resume mutex for %s during publication", id)
					}
					lock.Unlock()
				}
				if len(ids) > 1 {
					first, err := llm.NewSessionAPILogger(f.stateDir)
					if err != nil {
						t.Fatal(err)
					}
					if err := errors.Join(first.ReserveSession(ids[0]), first.Close()); err != nil {
						t.Fatalf("first target reserved before last admission: %v", err)
					}
				}
				if tc.name == "new member" {
					id := projectDeleteCanonicalSessionIDs[tc.count]
					writeSession(t, f.stateDir, id, f.project.CanonicalPath)
					if _, err := f.past.Rebuild(); err != nil {
						t.Fatal(err)
					}
					ids = append(ids, id)
				}
				if tc.name == "cancel" {
					cancel()
				} else {
					if err := publisher.Close(); err != nil {
						t.Fatal(err)
					}
					release()
				}
				select {
				case got := <-done:
					if tc.name == "cancel" {
						if !errors.Is(got.err, context.Canceled) || len(f.web.cfg.DeletionStore.Deleting()) != 0 {
							t.Fatalf("abandoned request: %+v", got)
						}
					} else {
						slices.Sort(got.deleted)
						if got.err != nil || got.skipped != 0 || !slices.Equal(got.deleted, ids) {
							t.Fatalf("one request: %+v, want %v", got, ids)
						}
					}
				case <-time.After(time.Second):
					t.Fatal("delete did not finish")
				}
				if current, err := os.Lstat(lockPath); err != nil || !os.SameFile(original, current) {
					t.Fatalf("admission lock replaced during cleanup: %v", err)
				}
				for _, id := range ids {
					_, err := os.Lstat(schema.SessionTranscriptPath(f.stateDir, id))
					if tc.name == "cancel" && err != nil || tc.name != "cancel" && !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("history %s after request: %v", id, err)
					}
				}
			})
		})
	}
}
