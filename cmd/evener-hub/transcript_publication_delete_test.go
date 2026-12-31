//go:build linux || darwin

package hub

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/internal/testwait"
)

// The installed test uses one go -overlay with two virtual files. The hook
// stays private in production and ordinary test binaries:
//
//	agent/transcript/barrier.go: package transcript; var Barrier = &idlePublicationBarrier
//	cmd/evener-hub/barrier_test.go: package hub; import "primeradiant.com/evener/agent/transcript"; func init() { publicationBarrier = transcript.Barrier }
var publicationBarrier *func(*os.File, bool)

// Run with release build metadata in a disposable installation with isolated
// process visibility, as for TestTranscriptCatchupInstalled. The extra argument
// is required even with the overlay: the worker inspects running commands.
func TestTranscriptPublicationDelete(t *testing.T) {
	if flag.Arg(0) != "transcript-publication-delete" {
		t.Skip("requires isolated process namespace and private install")
	}
	if publicationBarrier == nil {
		t.Fatal("missing publication barrier overlay")
	}
	if err := runMain([]string{"--help"}, io.Discard, defaultMainDeps()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		project, after bool
	}{
		{"session/before", false, false}, {"session/after", false, true},
		{"project/before", true, false}, {"project/after", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				deleteDuringPublication(t, tc.project, tc.after)
			})
		})
	}
}

func deleteDuringPublication(t *testing.T, wholeProject, after bool) {
	f := newTranscriptCatchupStore(t)
	project, err := identifier.ResolveProject(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := f.bucket(project.ID)
	meta := schema.SessionMeta{}
	meta.EnvInfo.WorkingDir = project.CanonicalPath
	ids := projectDeleteCanonicalSessionIDs[:3]
	first, target, late := ids[0], ids[1], ids[2]
	f.session(dir, first, meta)
	sibling := schema.SessionTranscriptPath(dir, first)
	untouched, err := os.ReadFile(sibling)
	if err != nil {
		t.Fatal(err)
	}
	plain := f.idle(dir, target, meta)
	path := schema.SessionTranscriptPath(dir, target)
	web := f.web()
	want := ids[1:2]
	req := appwire.Request{ID: appwire.NewIntID(1), Method: appwire.MethodEvenerSessionDelete,
		Params: mustMarshal(t, appwire.SessionDeleteParams{Ref: localAppRef(target)})}
	if wholeProject {
		want = ids
		req.Method = appwire.MethodEvenerProjectDelete
		req.Params = mustMarshal(t, appwire.ProjectDeleteParams{Key: project.ID, WorkingDir: project.CanonicalPath})
	}
	type result struct {
		response any
		err      error
	}
	done := make(chan result, 1)
	lock := filepath.Join(schema.SessionsDir(dir), "."+target+".history-lock")
	var claimed os.FileInfo
	var phases []bool
	testswap.Swap(t, publicationBarrier, func(_ *os.File, published bool) {
		phases = append(phases, published)
		if len(phases) > 2 || published != (len(phases) == 2) {
			t.Fatalf("publication sequence: %v", phases)
		}
		info, err := os.Stat(path)
		if err != nil || (info.Size() < int64(len(plain))) != published {
			t.Fatalf("physical generation after rename=%t: %v %v", published, info, err)
		}
		h, err := transcript.OpenHistory(path)
		if err != nil {
			t.Fatal(err)
		}
		logical, err := io.ReadAll(h)
		if err := errors.Join(err, h.Close()); err != nil || !bytes.Equal(logical, plain) {
			t.Fatalf("public history changed after rename=%t: %v", published, err)
		}
		if published == after {
			claimed, err = os.Lstat(lock)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				res, err := web.appRPC.Router().Dispatch(t.Context(), req)
				done <- result{res, err}
			}()
			synctest.Wait()
			if wholeProject {
				// Change the set after resolution. The same request must take
				// the new root into account when it finally gets admission.
				f.session(dir, late, meta)
				if _, err := web.cfg.Past.Rebuild(); err != nil {
					t.Fatal(err)
				}
			}
		}
		select {
		case got := <-done:
			t.Fatalf("request returned under publication claims: %+v", got)
		default:
		}
		for _, id := range ids[:2] {
			_, decided := web.cfg.DeletionStore.TargetState(localAppRef(id), id)
			_, listed := web.cfg.Past.Lookup(id)
			gone, err := schema.SessionMetaTombstoned(dir, id)
			if err != nil || gone || decided || !listed {
				t.Fatalf("premature deletion %s: tombstone=%t decided=%t listed=%t err=%v", id, gone, decided, listed, err)
			}
		}
	})
	var worker transcriptCatchup
	defer worker.close()
	batch, err := worker.step(t.Context(), web)
	if err != nil || batch.attempted != 1 || batch.archived != 1 || len(phases) != 2 {
		t.Fatalf("installed publication: %+v phases=%v err=%v", batch, phases, err)
	}
	got := testwait.Receive(t, "foreground deletion", done)
	var deleted []string
	switch res := got.response.(type) {
	case appwire.SessionDeleteResponse:
		if !wholeProject && len(res.Skipped) == 0 {
			deleted = res.Deleted
		}
	case appwire.ProjectDeleteResponse:
		if wholeProject && len(res.Skipped) == 0 {
			deleted = res.Deleted
		}
	}
	slices.Sort(deleted)
	if got.err != nil || !slices.Equal(deleted, want) {
		t.Fatalf("one request: %+v, want %v", got, want)
	}
	if current, err := os.Lstat(lock); err != nil || !os.SameFile(claimed, current) {
		t.Fatalf("publication lock replaced during cleanup: %v", err)
	}
	store, err := hubcore.NewDeletionStore(f.root)
	if err != nil || len(store.Deleting()) != 0 || len(web.cfg.DeletionStore.Deleting()) != 0 {
		t.Fatalf("unsettled deletion: %v", err)
	}
	entries, err := os.ReadDir(schema.SessionsDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range want {
		state, ok := store.TargetState(localAppRef(id), id)
		_, listed := web.cfg.Past.Lookup(id)
		gone, err := schema.SessionMetaTombstoned(dir, id)
		if err != nil || !gone || !ok || state != hubcore.DeletionStateDeleted || listed {
			t.Fatalf("%s: tombstone=%t state=%v listed=%t err=%v", id, gone, state, listed, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.Contains(name, id) && name != id+schema.SessionMetaTombstoneSuffix && name != "."+id+".history-lock" {
				t.Errorf("leftover artifact %s", name)
			}
		}
	}
	if _, err := web.cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	next, err := worker.step(t.Context(), web)
	if err != nil || next.attempted != 0 || wholeProject && len(web.cfg.Past.All()) != 0 {
		t.Fatalf("post-delete catchup: %+v err=%v", next, err)
	}
	if !wholeProject {
		_, listed := web.cfg.Past.Lookup(first)
		contents, err := os.ReadFile(sibling)
		if err != nil || !listed || !bytes.Equal(contents, untouched) || len(web.cfg.Past.All()) != 1 {
			t.Fatalf("sibling changed: listed=%t err=%v", listed, err)
		}
	}
}

func TestTranscriptDeleteRecovery(t *testing.T) {
	t.Run("plain", func(t *testing.T) { recoverTranscriptFamily(t, false) })
	t.Run("archived_child", func(t *testing.T) { recoverTranscriptFamily(t, true) })
}

func recoverTranscriptFamily(t *testing.T, archiveChild bool) {
	f := newTranscriptFamilyFixture(t)
	a, b := f.bucket(transcriptFamilyProjectA), f.bucket(transcriptFamilyProjectB)
	parent, child := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	plain := f.idle(a, parent, schema.SessionMeta{})
	f.idle(b, child, schema.SessionMeta{IsSubagent: true, ParentSessionID: parent, JobTreeRootSessionID: parent})
	if archiveChild {
		path := schema.SessionTranscriptPath(b, child)
		if ok, err := new(transcript.IdleBatch).ArchiveIdle(t.Context(), path, child, time.Now(), func(publish func() error) error { return publish() }); err != nil || !ok {
			t.Fatalf("archive child: %t, %v", ok, err)
		}
	}
	writer, _, err := transcript.OpenWriterForSession(schema.SessionTranscriptPath(a, parent), parent)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	// The hub stopped after committing the family decision, before the first tombstone.
	hubRoot := t.TempDir()
	store, err := hubcore.NewDeletionStore(hubRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Begin(transcriptFamilyProjectA, []hubcore.DeletionTarget{
		{Ref: localAppRef(parent), ThreadID: parent},
		{Ref: localAppRef(child), ThreadID: child, StateProjectID: transcriptFamilyProjectB},
	}); err != nil {
		t.Fatal(err)
	}

	restart := func(want hubcore.DeletionState, pending int) {
		t.Helper()
		web := NewWebServer(hubcore.WebConfig{
			HubStateRoot: hubRoot, StateDir: f.root, RunDir: t.TempDir(),
			Past: newRebuiltPastIndex(t, filepath.Join(f.root, "projects", "*")), Roster: hubcore.NewRosterWithEntries(),
		})
		disk, err := hubcore.NewDeletionStore(hubRoot)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(disk.Deleting()); got != pending {
			t.Fatalf("pending deletions = %d, want %d", got, pending)
		}
		for id, dir := range map[string]string{parent: a, child: b} {
			state, ok := disk.TargetState(localAppRef(id), id)
			if !ok || state != want {
				t.Fatalf("%s: state=%v, want %v", id, state, want)
			}
			_, err := dispatchAppwire[appwire.ThreadReadResponse](t.Context(), t, web.appRPC.Router(), appwire.MethodThreadRead,
				appwire.ThreadReadParams{Ref: localAppRef(id), IncludeTurns: true})
			if !isTargetDeletedError(err) {
				t.Fatalf("%s: thread read: %v", id, err)
			}
			gone := id == child || want == hubcore.DeletionStateDeleted
			tombstone, err := schema.SessionMetaTombstoned(dir, id)
			_, listed := web.cfg.Past.Lookup(id)
			if err != nil || tombstone != gone || listed == gone {
				t.Fatalf("%s: tombstone=%t listed=%t err=%v", id, tombstone, listed, err)
			}
			path := schema.SessionTranscriptPath(dir, id)
			if !gone {
				if contents, err := os.ReadFile(path); err != nil || !bytes.Equal(contents, plain) {
					t.Fatalf("held parent changed: %v", err)
				}
				continue
			}
			if late, err := transcript.NewWriter(path, transcript.Header{SessionID: id}); !errors.Is(err, schema.ErrSessionDeleted) {
				late.Close()
				t.Fatalf("%s: create after delete: %v", id, err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s: deleted transcript: %v", id, err)
			}
		}
	}
	restart(hubcore.DeletionStateDeleting, 1)
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	restart(hubcore.DeletionStateDeleted, 0)
}
