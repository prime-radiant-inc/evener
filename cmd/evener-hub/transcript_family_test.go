//go:build linux || darwin

package hub

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testperm"
)

const (
	transcriptFamilyProjectA = "project-a-0000000000"
	transcriptFamilyProjectB = "project-b-0000000000"
)

type transcriptFamilyFixture struct {
	t       *testing.T
	root    string
	buckets map[string]string
}

func newTranscriptFamilyFixture(t *testing.T) *transcriptFamilyFixture {
	t.Helper()
	return &transcriptFamilyFixture{t: t, root: t.TempDir(), buckets: map[string]string{}}
}

func (f *transcriptFamilyFixture) bucket(project string) string {
	f.t.Helper()
	if dir, ok := f.buckets[project]; ok {
		return dir
	}
	dir := filepath.Join(f.root, "projects", project)
	f.buckets[project] = dir
	return dir
}

func (f *transcriptFamilyFixture) session(stateDir, id string, meta schema.SessionMeta) {
	f.t.Helper()
	meta.ID = id
	if meta.ProfileID == "" {
		meta.ProfileID = "test"
	}
	if meta.Model == "" {
		meta.Model = "test-model"
	}
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = time.Unix(1700000000, 0).UTC()
	}
	if meta.UpdatedAt.IsZero() {
		meta.UpdatedAt = meta.CreatedAt
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		f.t.Fatalf("save session %s: %v", id, err)
	}
	writer, err := transcript.NewWriter(schema.SessionTranscriptPath(stateDir, id), transcript.Header{
		SessionID:       id,
		ParentSessionID: meta.ParentSessionID,
		CreatedAt:       meta.CreatedAt,
		ProfileID:       meta.ProfileID,
		Model:           meta.Model,
		WorkingDir:      meta.EnvInfo.WorkingDir,
	})
	if err != nil {
		f.t.Fatalf("create transcript %s: %v", id, err)
	}
	if err := writer.Close(); err != nil {
		f.t.Fatalf("close transcript %s: %v", id, err)
	}
}

type transcriptFamilyDelegateFixture struct {
	DelegateID        string
	ChildID           string
	ParentDelegateID  string
	VisibleSessionID  string
	ACPHarness        string
	TranscriptRef     string
	Task              string
	FrozenSkillBodies []string
	ResultSchema      map[string]any
}

func (f *transcriptFamilyFixture) journal(stateDir, rootID string, delegates ...transcriptFamilyDelegateFixture) string {
	f.t.Helper()
	return f.journalEvents(stateDir, rootID, transcriptFamilyCreations(rootID, delegates...))
}

func transcriptFamilyCreations(rootID string, delegates ...transcriptFamilyDelegateFixture) []map[string]any {
	events := make([]map[string]any, 0, len(delegates))
	for i, d := range delegates {
		transcriptRef := d.TranscriptRef
		if transcriptRef == "" {
			transcriptRef = "local:" + d.ChildID
		}
		descriptor := map[string]any{
			"child_session_id": d.ChildID,
			"transcript_ref":   transcriptRef,
			"owner_session_id": rootID,
			"task":             cmp.Or(d.Task, "family fixture work"),
			"agent_type":       "default",
			"config":           map[string]any{},
			"resumable":        true,
		}
		if d.FrozenSkillBodies != nil {
			descriptor["frozen_skill_bodies"] = d.FrozenSkillBodies
		}
		if d.ResultSchema != nil {
			descriptor["result_schema"] = d.ResultSchema
		}
		if d.ParentDelegateID != "" {
			descriptor["parent_delegate_id"] = d.ParentDelegateID
		}
		if d.VisibleSessionID != "" {
			descriptor["visible_session_id"] = d.VisibleSessionID
		}
		if d.ACPHarness != "" {
			descriptor["acp_harness"] = d.ACPHarness
		} else {
			descriptor["tool_name_ceiling"] = []string{"communicate"}
		}
		events = append(events, map[string]any{
			"kind":        "delegate_created",
			"seq":         i + 1,
			"delegate_id": d.DelegateID,
			"created":     map[string]any{"descriptor": descriptor},
		})
	}
	return events
}

// The last creation commits before construction. No child files are required
// for the controller to commit the terminal packet, outcome and closure.
func transcriptFamilyFailedStart(events []map[string]any) []map[string]any {
	id := events[len(events)-1]["delegate_id"].(string)
	add := func(kind string, payload map[string]any) {
		events = append(events, map[string]any{
			"seq": len(events) + 1, "delegate_id": id, "kind": "delegate_" + kind, kind: payload,
		})
	}
	at := time.Unix(1700000000, 0).UTC()
	add("run_started", map[string]any{"generation": 1, "trigger": "initial", "started_at": at})
	add("terminal_prepared", map[string]any{
		"generation": 1, "packet": map[string]any{"kind": "terminal_error", "message": "failed"},
	})
	add("run_finished", map[string]any{
		"generation": 1, "disposition": "terminal_error", "delivery_id": id + "/delivery/1",
		"outcome": map[string]any{"status": "failed", "reason": "construction_failed", "ended_at": at},
	})
	add("resumability_closed", map[string]any{"reason": "construction_failed"})
	return events
}

func (f *transcriptFamilyFixture) journalEvents(stateDir, rootID string, events []map[string]any) string {
	f.t.Helper()
	var raw strings.Builder
	raw.WriteString("{\"version\":1}\n")
	for i := 0; i < len(events); i += 1024 {
		batch, err := json.Marshal(map[string]any{"events": events[i:min(i+1024, len(events))]})
		if err != nil {
			f.t.Fatal(err)
		}
		raw.Write(batch)
		raw.WriteByte('\n')
	}
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw.String()), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *transcriptFamilyFixture) rawJournal(stateDir, rootID, content string) string {
	f.t.Helper()
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *transcriptFamilyFixture) longJournal(stateDir, rootID, lastChild string) {
	f.t.Helper()
	delegates := make([]transcriptFamilyDelegateFixture, 4097)
	for i := range delegates {
		delegates[i] = transcriptFamilyDelegateFixture{DelegateID: fmt.Sprintf("dlg-%d", i), ChildID: identifier.MustNewSessionID()}
	}
	delegates[len(delegates)-1].ChildID = lastChild
	f.journal(stateDir, rootID, delegates...)
}

func prepareTranscriptFamilyLookup(t *testing.T, lookup *transcriptFamilyLookup, budget int) {
	t.Helper()
	for range 10000 {
		ready, err := lookup.prepare(t.Context(), budget)
		if err != nil {
			t.Fatalf("prepare family lookup: %v", err)
		}
		if ready {
			return
		}
	}
	t.Fatal("family lookup preparation did not finish")
}

// resolveTranscriptFamily is the one-shot test helper; production wakes use
// prepare/resolve/revalidate explicitly.
func resolveTranscriptFamily(ctx context.Context, entries []hubcore.PastEntry, target hubcore.PastEntry) ([]hubcore.PastEntry, error) {
	lookup := newTranscriptFamilyLookup(entries)
	defer lookup.close()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ready, err := lookup.prepare(ctx, 64)
		if err != nil {
			return nil, err
		}
		if ready {
			return lookup.resolve(ctx, target)
		}
	}
}

func (f *transcriptFamilyFixture) installedEntries() []hubcore.PastEntry {
	f.t.Helper()
	past := closeOnCleanup(f.t, hubcore.NewPastIndex(filepath.Join(f.root, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		f.t.Fatal(err)
	}
	entries, _ := past.Installed()
	return append([]hubcore.PastEntry(nil), entries...)
}

func transcriptFamilyEntriesForBuckets(t *testing.T, stateDirs ...string) []hubcore.PastEntry {
	t.Helper()
	var entries []hubcore.PastEntry
	for _, dir := range stateDirs {
		files, err := schema.ListSessionMetaFiles(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if !file.Eligible {
				continue
			}
			meta, err := schema.LoadSessionMeta(dir, file.ID)
			if err != nil {
				t.Fatal(err)
			}
			entries = append(entries, hubcore.NewPastEntryFromMeta(meta, dir))
		}
	}
	slices.SortFunc(entries, func(a, b hubcore.PastEntry) int {
		return cmp.Or(
			cmp.Compare(filepath.Clean(a.StateDir), filepath.Clean(b.StateDir)),
			cmp.Compare(a.Row().ID, b.Row().ID),
		)
	})
	return entries
}

func transcriptFamilyEntry(t *testing.T, entries []hubcore.PastEntry, stateDir, id string) hubcore.PastEntry {
	t.Helper()
	for _, entry := range entries {
		if entry.StateDir == stateDir && entry.Row().ID == id {
			return entry
		}
	}
	t.Fatalf("catalog has no entry for %s in %s", id, stateDir)
	return hubcore.PastEntry{}
}

type transcriptFamilyMember struct {
	StateDir string
	ID       string
}

func sortedTranscriptFamilyMembers(members ...transcriptFamilyMember) []transcriptFamilyMember {
	out := slices.Clone(members)
	slices.SortFunc(out, func(a, b transcriptFamilyMember) int {
		return cmp.Or(
			cmp.Compare(filepath.Clean(a.StateDir), filepath.Clean(b.StateDir)),
			cmp.Compare(a.ID, b.ID),
		)
	})
	return out
}

func requireTranscriptFamily(t *testing.T, got []hubcore.PastEntry, want ...transcriptFamilyMember) {
	t.Helper()
	want = sortedTranscriptFamilyMembers(want...)
	if len(got) != len(want) {
		t.Fatalf("family size = %d, want %d: got %v", len(got), len(want), transcriptFamilyPairs(got))
	}
	for i, member := range want {
		if got[i].StateDir != member.StateDir || got[i].Row().ID != member.ID {
			t.Fatalf("family[%d] = (%s, %s), want (%s, %s): got %v",
				i, got[i].StateDir, got[i].Row().ID, member.StateDir, member.ID, transcriptFamilyPairs(got))
		}
	}
}

func requireTranscriptFamilyRefused(t *testing.T, got []hubcore.PastEntry, err error) {
	t.Helper()
	if !errors.Is(err, errTranscriptFamilyUncertain) {
		t.Fatalf("resolve error = %v, want uncertain membership refusal; members=%v", err, transcriptFamilyPairs(got))
	}
	if len(got) != 0 {
		t.Fatalf("refused family returned partial members: %v", transcriptFamilyPairs(got))
	}
}

func transcriptFamilyPairs(entries []hubcore.PastEntry) []transcriptFamilyMember {
	out := make([]transcriptFamilyMember, 0, len(entries))
	for _, entry := range entries {
		out = append(out, transcriptFamilyMember{StateDir: entry.StateDir, ID: entry.Row().ID})
	}
	return out
}

type transcriptFamilyTreeEntry struct {
	Path    string
	Mode    os.FileMode
	IsDir   bool
	ModTime time.Time
	Bytes   []byte
}

func snapshotTranscriptFamilyTree(t *testing.T, roots ...string) []transcriptFamilyTreeEntry {
	t.Helper()
	var out []transcriptFamilyTreeEntry
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			entry := transcriptFamilyTreeEntry{Path: path, Mode: info.Mode(), IsDir: d.IsDir(), ModTime: info.ModTime()}
			if !d.IsDir() {
				data, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				entry.Bytes = data
			}
			out = append(out, entry)
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	slices.SortFunc(out, func(a, b transcriptFamilyTreeEntry) int { return cmp.Compare(a.Path, b.Path) })
	return out
}

func requireTranscriptFamilyTreeUnchanged(t *testing.T, before []transcriptFamilyTreeEntry, roots ...string) {
	t.Helper()
	after := snapshotTranscriptFamilyTree(t, roots...)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("resolver touched source files under %v: before=%v after=%v", roots, before, after)
	}
}

func observeTranscriptVersions(t *testing.T, lookup *transcriptFamilyLookup, target hubcore.PastEntry) *transcriptFamilyVersion {
	t.Helper()
	_, versions, err := lookup.observe(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

func TestTranscriptFamilyDuringAppend(t *testing.T) {
	checkTranscriptFamilyDuringAppend(t, false)
}

func checkTranscriptFamilyDuringAppend(t *testing.T, installed bool) {
	f := newTranscriptCatchupStore(t)
	a, b := f.bucket(transcriptFamilyProjectA), f.bucket(transcriptFamilyProjectB)
	ids := sortedTranscriptIDs(t, 4)
	root, first, late, neighbor := ids[0], ids[1], ids[2], ids[3]
	f.idle(a, root, schema.SessionMeta{})
	meta := schema.SessionMeta{IsSubagent: true, ParentSessionID: root, JobTreeRootSessionID: root}
	f.idle(a, first, meta)
	childBytes := f.idle(b, late, meta)
	plain := f.idle(b, neighbor, schema.SessionMeta{})
	events := transcriptFamilyCreations(root,
		transcriptFamilyDelegateFixture{DelegateID: "first", ChildID: first, Task: strings.Repeat("x", 4<<20)},
		transcriptFamilyDelegateFixture{DelegateID: "late", ChildID: late})
	path := f.journalEvents(a, root, events[:1])
	web := f.web()
	entries, _ := web.cfg.Past.Installed()
	worker := transcriptCatchup{families: newTranscriptFamilyLookup(entries)}
	defer worker.close()
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		var ready bool
		var prepErr error
		go func() {
			ready, prepErr = worker.families.prepare(t.Context(), 128)
			close(done)
		}()
		synctest.Wait() // The scan is resting inside the first batch.
		out, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewEncoder(out).Encode(map[string]any{"events": events[1:]})
		if err := errors.Join(err, out.Sync(), out.Close()); err != nil {
			t.Fatal(err)
		}
		<-done
		if prepErr != nil || !ready {
			t.Fatalf("prepare ready=%v: %v", ready, prepErr)
		}
	})
	idle := transcriptFamilyEntry(t, entries, b, neighbor)
	child := transcriptFamilyEntry(t, entries, b, late)
	members, err := worker.families.resolve(t.Context(), idle)
	if err != nil {
		t.Fatal(err)
	}
	requireTranscriptFamily(t, members, transcriptFamilyMember{b, neighbor})
	members, err = worker.families.resolve(t.Context(), child)
	if err != nil {
		t.Fatal(err)
	}
	requireTranscriptFamily(t, members, transcriptFamilyMember{a, root}, transcriptFamilyMember{a, first}, transcriptFamilyMember{b, late})
	if !installed {
		return
	}
	drop, _, err := schema.AdmitTranscript(t.Context(), a, root)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	var codec transcript.IdleBatch
	if published, err := worker.archive(t.Context(), web, idle, time.Now(), &codec); err != nil || !published {
		t.Fatalf("neighbor published=%v: %v", published, err)
	}
	assertLogicalHistory(t, pastTranscriptPath(idle), plain)
	if published, err := worker.archive(t.Context(), web, child, time.Now(), &codec); published || !errors.Is(err, schema.ErrTranscriptBusy) {
		t.Fatalf("child published=%v: %v", published, err)
	}
	if !bytes.Equal(fileBytes(t, pastTranscriptPath(child)), childBytes) {
		t.Fatal("child changed while root was busy")
	}
}

func TestTranscriptFamilyAfterDeletion(t *testing.T) {
	checkTranscriptFamilyAfterDeletion(t, false)
}

func checkTranscriptFamilyAfterDeletion(t *testing.T, installed bool) {
	for _, deleted := range []string{"parent", "delegate", "intermediate"} {
		t.Run(deleted, func(t *testing.T) {
			f := newTranscriptCatchupStore(t)
			dir := f.bucket(transcriptFamilyProjectA)
			root, child, sibling := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
			f.idle(dir, root, schema.SessionMeta{})
			meta := schema.SessionMeta{IsSubagent: true, ParentSessionID: root, JobTreeRootSessionID: root}
			f.idle(dir, child, meta)
			second := transcriptFamilyDelegateFixture{DelegateID: "second", ChildID: sibling}
			switch deleted {
			case "intermediate":
				meta.ParentSessionID = child
				second.ParentDelegateID = "first"
			case "parent":
				meta.JobTreeRootSessionID = ""
			}
			other := f.bucket(transcriptFamilyProjectB)
			plain := f.idle(other, sibling, meta)
			f.journal(dir, root, transcriptFamilyDelegateFixture{DelegateID: "first", ChildID: child}, second)
			web := f.web()
			store := web.cfg.DeletionStore
			remove, keep := root, child
			if deleted != "parent" {
				remove, keep = child, root
			}
			response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(remove)})
			if err != nil || len(response.Deleted) != 1 {
				t.Fatalf("delete: %+v %v", response, err)
			}
			if state, ok := store.TargetState("", remove); !ok || state != hubcore.DeletionStateDeleted {
				t.Fatalf("deletion state: %v %v", state, ok)
			}
			entries := f.installedEntries()
			if len(entries) != 2 {
				t.Fatalf("retained entries: %v", transcriptFamilyPairs(entries))
			}
			lookup := newTranscriptFamilyLookup(entries)
			defer lookup.close()
			prepareTranscriptFamilyLookup(t, lookup, 100)
			members, err := lookup.resolve(t.Context(), entries[0])
			requireTranscriptFamilyRefused(t, members, err)
			pending, err := hubcore.NewDeletionStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pending.BeginSession(transcriptFamilyProjectA, hubcore.DeletionTarget{ThreadID: remove}); err != nil {
				t.Fatal(err)
			}
			lookup.deletions = pending
			members, err = lookup.resolve(t.Context(), entries[0])
			requireTranscriptFamilyRefused(t, members, err)
			lookup.deletions = store
			for _, target := range entries {
				members, versions, err := lookup.observe(t.Context(), target)
				if err != nil {
					t.Fatal(err)
				}
				requireTranscriptFamily(t, members, transcriptFamilyMember{dir, keep}, transcriptFamilyMember{other, sibling})
				if _, err := lookup.revalidate(t.Context(), target, versions); err != nil {
					t.Fatal(err)
				}
			}
			if !installed {
				another := identifier.MustNewSessionID()
				f.idle(dir, another, schema.SessionMeta{})
				f.journal(dir, another, transcriptFamilyDelegateFixture{DelegateID: "conflict", ChildID: remove})
				lookup.refresh(f.installedEntries())
				prepareTranscriptFamilyLookup(t, lookup, 100)
				members, err = lookup.resolve(t.Context(), entries[0])
				requireTranscriptFamilyRefused(t, members, err)
				return
			}
			web = f.web()
			var worker transcriptCatchup
			defer worker.close()
			drop, _, err := schema.AdmitTranscript(t.Context(), dir, keep)
			if err != nil {
				t.Fatal(err)
			}
			batch, err := worker.step(t.Context(), web)
			drop()
			if err != nil || batch.inspected != 2 || batch.archived != 0 {
				t.Fatalf("busy family: %+v %v", batch, err)
			}
			if batch, err := worker.step(t.Context(), web); err != nil || batch.archived != 2 {
				t.Fatalf("released family: %+v %v", batch, err)
			}
			path := schema.SessionTranscriptPath(other, sibling)
			writer, _, err := transcript.OpenWriterForSession(path, sibling)
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if restored, err := os.ReadFile(path); err != nil || !bytes.Equal(restored, plain) {
				t.Fatalf("restored %d of %d bytes: %v", len(restored), len(plain), err)
			}
		})
	}
}

func TestTranscriptFamilyFailedStart(t *testing.T) {
	f := newTranscriptFamilyFixture(t)
	dir, other := f.bucket(transcriptFamilyProjectA), f.bucket(transcriptFamilyProjectB)
	root, missing := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	f.session(dir, root, schema.SessionMeta{})
	f.session(other, identifier.MustNewSessionID(), schema.SessionMeta{})
	failed := transcriptFamilyDelegateFixture{DelegateID: "failed", ChildID: missing}
	events := transcriptFamilyFailedStart(transcriptFamilyCreations(root, failed))
	f.journalEvents(dir, root, events)
	entries := f.installedEntries()
	target := transcriptFamilyEntry(t, entries, dir, root)
	lookup := newTranscriptFamilyLookup(entries)
	defer lookup.close()
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lookup.deletions = store
	prepareTranscriptFamilyLookup(t, lookup, 100)
	members, versions, err := lookup.observe(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	requireTranscriptFamily(t, members, transcriptFamilyMember{dir, root})
	refuse := func() {
		t.Helper()
		members, err := lookup.revalidate(t.Context(), target, versions)
		requireTranscriptFamilyRefused(t, members, err)
	}
	for _, path := range []string{
		schema.SessionMetaPath(other, missing), schema.SessionTranscriptPath(other, missing),
		schema.SessionAPILogPath(other, missing), schema.SessionLivelockPath(other, missing),
		filepath.Join(schema.SessionsDir(other), missing+schema.SessionMetaTombstoneSuffix),
		schema.SessionDelegateJournalPath(other, missing),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		refuse()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	workDir := schema.SessionWorkDir(other, missing)
	if err := os.Remove(workDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "absent"), workDir); err != nil {
		t.Fatal(err)
	}
	refuse()
	if err := os.Remove(workDir); err != nil {
		t.Fatal(err)
	}
	f.journal(dir, root)
	refuse()
	f.journalEvents(dir, root, events[:len(events)-1])
	refuse()
	otherFailure := transcriptFamilyFailedStart(transcriptFamilyCreations(root, failed))
	otherFailure[len(otherFailure)-1]["resumability_closed"] = map[string]any{"reason": "working_dir_missing"}
	f.journalEvents(dir, root, otherFailure)
	refuse()
	reported := transcriptFamilyFailedStart(transcriptFamilyCreations(root, failed))
	reported[2]["terminal_prepared"].(map[string]any)["packet"].(map[string]any)["kind"] = "reported"
	reported[3]["run_finished"].(map[string]any)["disposition"] = "reported"
	f.journalEvents(dir, root, reported)
	refuse()
	failed.ACPHarness = "fixture"
	f.journalEvents(dir, root, transcriptFamilyFailedStart(transcriptFamilyCreations(root, failed)))
	refuse()
	f.journalEvents(dir, root, events)
	if _, err := lookup.revalidate(t.Context(), target, versions); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginSession(transcriptFamilyProjectA, hubcore.DeletionTarget{ThreadID: missing}); err != nil {
		t.Fatal(err)
	}
	refuse()
}

func TestResolveTranscriptFamily(t *testing.T) {
	t.Run("retain only catalog identity and ownership", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		id, workspace := identifier.MustNewSessionID(), identifier.MustNewSessionID()
		f.session(dir, id, schema.SessionMeta{WorkspaceRef: "local:" + workspace, OriginalPrompt: "private prompt", LastMessage: "private response"})
		entries := f.installedEntries()
		row := entries[0].Row()
		if row.PromptPrefix == "" || row.LastMessage == "" || row.Ref().ThreadID != workspace {
			t.Fatal("fixture lacks resident payload or workspace takeover")
		}
		got, err := resolveTranscriptFamily(t.Context(), entries, entries[0])
		if err != nil {
			t.Fatal(err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir, ID: id})
		member := got[0].Row()
		if member.Ref() != row.Ref() || member.Revision != row.Revision || !member.UpdatedAt.Equal(row.UpdatedAt) {
			t.Fatal("lost workspace or catalog version")
		}
		if member.PromptPrefix != "" || member.LastMessage != "" {
			t.Error("family retained resident conversation content")
		}
		entries[0] = hubcore.NewDerivedPastEntry(row.Meta(), dir)
		got, err = resolveTranscriptFamily(t.Context(), entries, entries[0])
		requireTranscriptFamilyRefused(t, got, err)
	})

	t.Run("valid idle standalone root", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "standalone"})
		entries := f.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dir)

		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		if err != nil {
			t.Fatalf("resolve standalone root: %v", err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir, ID: rootID})
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("nested and cross-project delegates", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dirA := f.bucket(transcriptFamilyProjectA)
		dirB := f.bucket(transcriptFamilyProjectB)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		nestedID := identifier.MustNewSessionID()
		f.session(dirA, rootID, schema.SessionMeta{Name: "root"})
		f.session(dirA, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID, Name: "child",
		})
		f.session(dirB, nestedID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: childID, JobTreeRootSessionID: rootID, Name: "nested",
			EnvInfo: schema.EnvironmentInfo{WorkingDir: filepath.Join(f.root, "other-project")},
		})
		f.journal(dirA, rootID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID},
			transcriptFamilyDelegateFixture{DelegateID: "dlg-nested", ChildID: nestedID, ParentDelegateID: "dlg-child", VisibleSessionID: childID},
		)
		entries := f.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dirA, dirB)
		want := sortedTranscriptFamilyMembers(
			transcriptFamilyMember{StateDir: dirA, ID: rootID},
			transcriptFamilyMember{StateDir: dirA, ID: childID},
			transcriptFamilyMember{StateDir: dirB, ID: nestedID},
		)

		for _, target := range []transcriptFamilyMember{
			{StateDir: dirA, ID: rootID},
			{StateDir: dirA, ID: childID},
			{StateDir: dirB, ID: nestedID},
		} {
			got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, target.StateDir, target.ID))
			if err != nil {
				t.Fatalf("resolve family from %s: %v", target.ID, err)
			}
			requireTranscriptFamily(t, got, want...)
		}

		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		prepareTranscriptFamilyLookup(t, lookup, 32)
		for _, target := range []transcriptFamilyMember{
			{StateDir: dirA, ID: rootID},
			{StateDir: dirB, ID: nestedID},
		} {
			got, err := lookup.resolve(t.Context(), transcriptFamilyEntry(t, entries, target.StateDir, target.ID))
			if err != nil {
				t.Fatalf("lookup.resolve from %s: %v", target.ID, err)
			}
			requireTranscriptFamily(t, got, want...)
		}
		requireTranscriptFamilyTreeUnchanged(t, before, dirA, dirB)
	})

	t.Run("alternate bucket", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		rootDir := filepath.Join(f.root, "alternate-state-0000000000")
		childDir := filepath.Join(f.root, "alternate-other-0000000000")
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f.session(rootDir, rootID, schema.SessionMeta{Name: "alternate root"})
		f.session(childDir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		f.journal(rootDir, rootID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-alt", ChildID: childID, VisibleSessionID: rootID})
		entries := transcriptFamilyEntriesForBuckets(t, rootDir, childDir)
		before := snapshotTranscriptFamilyTree(t, rootDir, childDir)

		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, childDir, childID))
		if err != nil {
			t.Fatalf("resolve alternate bucket: %v", err)
		}
		requireTranscriptFamily(t, got,
			transcriptFamilyMember{StateDir: rootDir, ID: rootID},
			transcriptFamilyMember{StateDir: childDir, ID: childID},
		)
		requireTranscriptFamilyTreeUnchanged(t, before, rootDir, childDir)
	})

	t.Run("independent fork and aside", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		forkID := identifier.MustNewSessionID()
		asideID := identifier.MustNewSessionID()
		forkChildID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "original"})
		f.session(dir, forkID, schema.SessionMeta{
			Name: "fork", ParentSessionID: rootID, DivergenceTurn: 1,
		})
		f.session(dir, asideID, schema.SessionMeta{
			Name: "aside", ParentSessionID: rootID, DivergenceTurn: 5,
		})
		f.session(dir, forkChildID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: forkID, JobTreeRootSessionID: forkID,
		})
		f.journal(dir, forkID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-fork-child", ChildID: forkChildID, VisibleSessionID: forkID})
		entries := f.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dir)

		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		if err != nil {
			t.Fatalf("resolve original root: %v", err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir, ID: rootID})

		got, err = resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, forkID))
		if err != nil {
			t.Fatalf("resolve fork: %v", err)
		}
		requireTranscriptFamily(t, got,
			transcriptFamilyMember{StateDir: dir, ID: forkID},
			transcriptFamilyMember{StateDir: dir, ID: forkChildID},
		)

		got, err = resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, asideID))
		if err != nil {
			t.Fatalf("resolve aside: %v", err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir, ID: asideID})
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("orphan durable edges", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		entries := f.installedEntries()

		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, childID))
		requireTranscriptFamilyRefused(t, got, err)
		got, err = resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		requireTranscriptFamilyRefused(t, got, err)

		missingRoot := identifier.MustNewSessionID()
		loneDir := f.bucket(transcriptFamilyProjectB)
		loneID := identifier.MustNewSessionID()
		f.session(loneDir, loneID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: missingRoot, JobTreeRootSessionID: missingRoot,
		})
		entries = f.installedEntries()
		got, err = resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, loneDir, loneID))
		requireTranscriptFamilyRefused(t, got, err)
	})

	t.Run("incomplete durable edge", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, // missing JobTreeRootSessionID
		})
		f.journal(dir, rootID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID})
		entries := f.installedEntries()

		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		requireTranscriptFamilyRefused(t, got, err)
	})

	t.Run("pending reservation", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		pendingChild := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.journal(dir, rootID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-pending", ChildID: pendingChild, VisibleSessionID: rootID})
		if err := os.WriteFile(schema.SessionAPILogPath(dir, pendingChild), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		entries := f.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dir)

		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("torn journal", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		path := f.journal(dir, rootID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID})
		fh, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fh.WriteString(`{"events":[{"kind":"delegate_run_started","seq":2`); err != nil {
			_ = fh.Close()
			t.Fatal(err)
		}
		if err := fh.Close(); err != nil {
			t.Fatal(err)
		}
		entries := f.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dir)

		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		requireTranscriptFamilyRefused(t, got, err)
		got, err = resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, childID))
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("cycles", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		firstID := identifier.MustNewSessionID()
		secondID := identifier.MustNewSessionID()
		f.session(dir, firstID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: secondID, JobTreeRootSessionID: firstID,
		})
		f.session(dir, secondID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: firstID, JobTreeRootSessionID: firstID,
		})
		entries := f.installedEntries()
		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, firstID))
		requireTranscriptFamilyRefused(t, got, err)
		got, err = resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, secondID))
		requireTranscriptFamilyRefused(t, got, err)

		cycleDir := f.bucket(transcriptFamilyProjectB)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f.session(cycleDir, rootID, schema.SessionMeta{Name: "root"})
		f.session(cycleDir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		f.journal(cycleDir, rootID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-self", ChildID: rootID, VisibleSessionID: rootID, ACPHarness: "fixture"},
			transcriptFamilyDelegateFixture{DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID, ACPHarness: "fixture"},
		)
		entries = f.installedEntries()
		got, err = resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, cycleDir, rootID))
		requireTranscriptFamilyRefused(t, got, err)
	})

	t.Run("stale catalog", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		otherID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, otherID, schema.SessionMeta{Name: "other"})
		entries := f.installedEntries()
		meta, err := schema.LoadSessionMeta(dir, rootID)
		if err != nil {
			t.Fatal(err)
		}
		meta.IsSubagent, meta.ParentSessionID, meta.JobTreeRootSessionID = true, otherID, otherID
		if err := schema.SaveSessionMeta(dir, meta); err != nil {
			t.Fatal(err)
		}
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)

		childDir := f.bucket(transcriptFamilyProjectB)
		root2 := identifier.MustNewSessionID()
		child2 := identifier.MustNewSessionID()
		f.session(childDir, root2, schema.SessionMeta{Name: "root2"})
		f.session(childDir, child2, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: root2, JobTreeRootSessionID: root2,
		})
		f.journal(childDir, root2,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-child2", ChildID: child2, VisibleSessionID: root2})
		entries = f.installedEntries()
		if err := os.Remove(schema.SessionMetaPath(childDir, child2)); err != nil {
			t.Fatal(err)
		}
		before = snapshotTranscriptFamilyTree(t, dir, childDir)
		got, err = resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, childDir, root2))
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir, childDir)
	})

	t.Run("tombstoned member", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		f.journal(dir, rootID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID})
		entries := f.installedEntries()
		if err := schema.TombstoneSessionMeta(dir, childID, nil); err != nil {
			t.Fatal(err)
		}
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("duplicate IDs", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dirA := f.bucket(transcriptFamilyProjectA)
		dirB := f.bucket(transcriptFamilyProjectB)
		duplicateID := identifier.MustNewSessionID()
		f.session(dirA, duplicateID, schema.SessionMeta{Name: "copy a"})
		f.session(dirB, duplicateID, schema.SessionMeta{Name: "copy b"})
		entries := transcriptFamilyEntriesForBuckets(t, dirA, dirB)
		if len(entries) != 2 {
			t.Fatalf("duplicate fixture entries = %d, want 2", len(entries))
		}
		got, err := resolveTranscriptFamily(t.Context(), entries, entries[0])
		requireTranscriptFamilyRefused(t, got, err)

		f2 := newTranscriptFamilyFixture(t)
		dir := f2.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f2.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f2.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		f2.journal(dir, rootID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-first", ChildID: childID, VisibleSessionID: rootID},
			transcriptFamilyDelegateFixture{DelegateID: "dlg-second", ChildID: childID, VisibleSessionID: rootID},
		)
		entries = f2.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err = resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)

		f3 := newTranscriptFamilyFixture(t)
		hiddenA := f3.bucket(transcriptFamilyProjectA)
		hiddenB := f3.bucket(transcriptFamilyProjectB)
		hiddenID := identifier.MustNewSessionID()
		f3.session(hiddenA, hiddenID, schema.SessionMeta{Name: "hidden a"})
		f3.session(hiddenB, hiddenID, schema.SessionMeta{Name: "hidden b"})
		entries = f3.installedEntries()
		if len(entries) != 1 {
			t.Fatalf("catalog entries for hidden duplicate = %d, want 1", len(entries))
		}
		before = snapshotTranscriptFamilyTree(t, hiddenA, hiddenB)
		got, err = resolveTranscriptFamily(t.Context(), entries, entries[0])
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, hiddenA, hiddenB)
	})

	t.Run("deep family", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		prevDelegate := ""
		prevSession := rootID
		delegates := make([]transcriptFamilyDelegateFixture, 0, 300)
		for i := range 300 {
			childID := identifier.MustNewSessionID()
			delegateID := fmt.Sprintf("dlg-%d", i)
			f.session(dir, childID, schema.SessionMeta{
				IsSubagent: true, ParentSessionID: prevSession, JobTreeRootSessionID: rootID,
			})
			delegates = append(delegates, transcriptFamilyDelegateFixture{
				DelegateID: delegateID, ChildID: childID, ParentDelegateID: prevDelegate, VisibleSessionID: prevSession,
			})
			prevDelegate = delegateID
			prevSession = childID
		}
		f.journal(dir, rootID, delegates...)
		entries := f.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, prevSession))
		sort.Slice(entries, func(i, j int) bool { return entries[i].Row().ID < entries[j].Row().ID })
		if err != nil || !reflect.DeepEqual(transcriptFamilyPairs(got), transcriptFamilyPairs(entries)) {
			t.Fatalf("resolved %d of %d entries: %v", len(got), len(entries), err)
		}
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("root claimed by another journal", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootA := identifier.MustNewSessionID()
		rootB := identifier.MustNewSessionID()
		f.session(dir, rootA, schema.SessionMeta{Name: "root a"})
		f.session(dir, rootB, schema.SessionMeta{Name: "root b"})
		f.journal(dir, rootA, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-root-b", ChildID: rootB, VisibleSessionID: rootA,
		})
		entries := f.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dir)
		for _, target := range []transcriptFamilyMember{{StateDir: dir, ID: rootA}, {StateDir: dir, ID: rootB}} {
			got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, target.StateDir, target.ID))
			requireTranscriptFamilyRefused(t, got, err)
		}
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("two roots claim one child", func(t *testing.T) {
		f2 := newTranscriptFamilyFixture(t)
		dir2 := f2.bucket(transcriptFamilyProjectA)
		claimA := identifier.MustNewSessionID()
		claimB := identifier.MustNewSessionID()
		child := identifier.MustNewSessionID()
		f2.session(dir2, claimA, schema.SessionMeta{Name: "claim a"})
		f2.session(dir2, claimB, schema.SessionMeta{Name: "claim b"})
		f2.session(dir2, child, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: claimA, JobTreeRootSessionID: claimA,
		})
		f2.journal(dir2, claimA, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-a-child", ChildID: child, VisibleSessionID: claimA,
		})
		f2.journal(dir2, claimB, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-b-child", ChildID: child, VisibleSessionID: claimB,
		})
		entries := f2.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dir2)
		for _, target := range []transcriptFamilyMember{{StateDir: dir2, ID: claimA}, {StateDir: dir2, ID: child}} {
			got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, target.StateDir, target.ID))
			requireTranscriptFamilyRefused(t, got, err)
		}
		requireTranscriptFamilyTreeUnchanged(t, before, dir2)
	})

	t.Run("mismatched transcript ref", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		otherID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		f.journal(dir, rootID, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID,
			TranscriptRef: "local:" + otherID,
		})
		entries := f.installedEntries()
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("hidden canonical root journals", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		targetID := identifier.MustNewSessionID()
		hiddenRoot := identifier.MustNewSessionID()
		f.session(dir, targetID, schema.SessionMeta{Name: "target"})
		f.journal(dir, hiddenRoot, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-hidden", ChildID: targetID, VisibleSessionID: hiddenRoot,
		})
		entries := transcriptFamilyEntriesForBuckets(t, dir)
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		prepareTranscriptFamilyLookup(t, lookup, 16)
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := lookup.resolve(t.Context(), entries[0])
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)

		if err := os.Remove(schema.SessionDelegateJournalPath(dir, hiddenRoot)); err != nil {
			t.Fatal(err)
		}
		lookup.refresh(entries)
		prepareTranscriptFamilyLookup(t, lookup, 16)
		got, err = lookup.resolve(t.Context(), entries[0])
		if err != nil {
			t.Fatalf("resolve after hidden journal removal: %v", err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir, ID: targetID})

		f2 := newTranscriptFamilyFixture(t)
		dirA := f2.bucket(transcriptFamilyProjectA)
		dirB := f2.bucket(transcriptFamilyProjectB)
		targetB := identifier.MustNewSessionID()
		hiddenB := identifier.MustNewSessionID()
		f2.session(dirA, targetB, schema.SessionMeta{Name: "target sibling"})
		f2.journal(dirB, hiddenB, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-hidden-b", ChildID: targetB, VisibleSessionID: hiddenB,
		})
		entriesB := transcriptFamilyEntriesForBuckets(t, dirA)
		lookupB := newTranscriptFamilyLookup(entriesB)
		t.Cleanup(lookupB.close)
		prepareTranscriptFamilyLookup(t, lookupB, 16)
		got, err = lookupB.resolve(t.Context(), entriesB[0])
		requireTranscriptFamilyRefused(t, got, err)
	})

	t.Run("non-directory names do not claim families", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		target, linked := identifier.MustNewSessionID(), identifier.MustNewSessionID()
		f.session(dir, target, schema.SessionMeta{})
		outside := t.TempDir()
		f.journal(outside, linked, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-link", ChildID: target, VisibleSessionID: linked,
		})
		if err := os.Symlink(schema.SessionWorkDir(outside, linked), schema.SessionWorkDir(dir, linked)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(schema.SessionWorkDir(dir, identifier.MustNewSessionID()), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		entries := transcriptFamilyEntriesForBuckets(t, dir)
		got, err := resolveTranscriptFamily(t.Context(), entries, entries[0])
		if err != nil {
			t.Fatal(err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir, ID: target})
	})

	t.Run("large installed catalog", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		a, b := f.bucket(transcriptFamilyProjectA), f.bucket(transcriptFamilyProjectB)
		healthy, claimed, hidden := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
		for _, id := range []string{healthy, claimed, hidden} {
			f.session(a, id, schema.SessionMeta{})
		}
		entries := make([]hubcore.PastEntry, 65537)
		n := copy(entries, transcriptFamilyEntriesForBuckets(t, a))
		for i := n; i < len(entries); i++ {
			entries[i] = hubcore.NewPastEntryFromMeta(schema.SessionMeta{ID: identifier.MustNewSessionID()}, a)
		}
		before := snapshotTranscriptFamilyTree(t, f.root)
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		if ready, err := lookup.prepare(t.Context(), 128); err != nil || ready {
			t.Fatalf("first slice ready=%v err=%v", ready, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := lookup.prepare(ctx, 128); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		prepareTranscriptFamilyLookup(t, lookup, 128)
		target := transcriptFamilyEntry(t, entries, a, healthy)
		got, err := lookup.resolve(t.Context(), target)
		if err != nil {
			t.Fatal(err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: a, ID: healthy})
		requireTranscriptFamilyTreeUnchanged(t, before, f.root)

		last := entries[len(entries)-1].Row().ID
		f.journal(a, last, transcriptFamilyDelegateFixture{DelegateID: "dlg-installed", ChildID: claimed})
		f.journal(b, last, transcriptFamilyDelegateFixture{DelegateID: "dlg-hidden", ChildID: hidden})
		before = snapshotTranscriptFamilyTree(t, f.root)
		lookup.refresh(entries)
		prepareTranscriptFamilyLookup(t, lookup, 128)
		for _, id := range []string{claimed, hidden} {
			got, err = lookup.resolve(t.Context(), transcriptFamilyEntry(t, entries, a, id))
			requireTranscriptFamilyRefused(t, got, err)
		}
		got, err = lookup.resolve(t.Context(), target)
		if err != nil {
			t.Fatal(err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: a, ID: healthy})
		requireTranscriptFamilyTreeUnchanged(t, before, f.root)
	})

	t.Run("long journal protects its last claim", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		a, b := f.bucket(transcriptFamilyProjectA), f.bucket(transcriptFamilyProjectB)
		root, claimed, healthy := identifier.MustNewSessionID(), identifier.MustNewSessionID(), identifier.MustNewSessionID()
		f.session(a, root, schema.SessionMeta{})
		f.session(b, claimed, schema.SessionMeta{})
		f.session(b, healthy, schema.SessionMeta{})
		f.longJournal(a, root, claimed)
		entries := f.installedEntries()
		before := snapshotTranscriptFamilyTree(t, f.root)
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		prepareTranscriptFamilyLookup(t, lookup, 1)
		got, err := lookup.resolve(t.Context(), transcriptFamilyEntry(t, entries, b, healthy))
		if err != nil {
			t.Fatal(err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: b, ID: healthy})
		got, err = lookup.resolve(t.Context(), transcriptFamilyEntry(t, entries, b, claimed))
		requireTranscriptFamilyRefused(t, got, err)
		got, err = lookup.resolve(t.Context(), transcriptFamilyEntry(t, entries, a, root))
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, f.root)
	})

	t.Run("incremental bounded prepare", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		targetID := identifier.MustNewSessionID()
		f.session(dir, targetID, schema.SessionMeta{Name: "target"})
		for i := range 4 {
			hidden := identifier.MustNewSessionID()
			claimed := identifier.MustNewSessionID()
			f.journal(dir, hidden, transcriptFamilyDelegateFixture{
				DelegateID: fmt.Sprintf("dlg-hidden-%d", i), ChildID: claimed, VisibleSessionID: hidden,
			})
		}
		entries := transcriptFamilyEntriesForBuckets(t, dir)
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		ready, err := lookup.prepare(t.Context(), 4)
		if err != nil {
			t.Fatalf("bounded prepare: %v", err)
		}
		if ready {
			t.Fatal("prepare completed a multi-step scan in one budget unit")
		}
		if lookup.prep.currentDir == nil {
			t.Fatal("bounded prepare did not reach an open bucket scan")
		}
		if _, err := lookup.resolve(t.Context(), entries[0]); err == nil {
			t.Fatal("resolve succeeded before preparation was ready")
		}
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := lookup.prepare(cancelled, 1); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled prepare error = %v", err)
		}
		if lookup.prep.currentDir != nil {
			t.Fatal("cancelled prepare left a directory handle open")
		}
		calls := 1
		for !ready {
			calls++
			if calls > 10000 {
				t.Fatal("bounded prepare did not finish")
			}
			ready, err = lookup.prepare(t.Context(), 1)
			if err != nil {
				t.Fatalf("bounded prepare: %v", err)
			}
		}
		if calls <= 1 {
			t.Fatal("bounded prepare did not require more than one call")
		}
		got, err := lookup.resolve(t.Context(), entries[0])
		if err != nil {
			t.Fatalf("resolve after bounded prepare: %v", err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir, ID: targetID})
		lookup.close()
	})

	t.Run("refresh changing entries", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := filepath.Join(f.root, "custom-state-0000000000")
		targetID := identifier.MustNewSessionID()
		claimingRoot := identifier.MustNewSessionID()
		f.session(dir, targetID, schema.SessionMeta{Name: "target"})
		f.session(dir, claimingRoot, schema.SessionMeta{Name: "claiming root"})
		f.journal(dir, claimingRoot, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-claim", ChildID: targetID, VisibleSessionID: claimingRoot,
		})
		entriesAll := transcriptFamilyEntriesForBuckets(t, dir)
		lookup := newTranscriptFamilyLookup(entriesAll)
		t.Cleanup(lookup.close)
		prepareTranscriptFamilyLookup(t, lookup, 16)
		got, err := lookup.resolve(t.Context(), transcriptFamilyEntry(t, entriesAll, dir, targetID))
		requireTranscriptFamilyRefused(t, got, err)

		entries := []hubcore.PastEntry{transcriptFamilyEntry(t, entriesAll, dir, targetID)}
		lookup.refresh(entries)
		prepareTranscriptFamilyLookup(t, lookup, 16)
		got, err = lookup.resolve(t.Context(), entries[0])
		if err != nil {
			t.Fatalf("resolve after refresh: %v", err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir, ID: targetID})
	})

	t.Run("fresh re-resolve detects journal and metadata changes", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		f.journal(dir, rootID, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID,
		})
		entries := f.installedEntries()
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		prepareTranscriptFamilyLookup(t, lookup, 32)
		target := transcriptFamilyEntry(t, entries, dir, rootID)
		versions := observeTranscriptVersions(t, lookup, target)
		fresh, err := lookup.revalidate(t.Context(), target, versions)
		if err != nil {
			t.Fatalf("unchanged fresh re-resolve: %v", err)
		}
		requireTranscriptFamily(t, fresh,
			transcriptFamilyMember{StateDir: dir, ID: rootID},
			transcriptFamilyMember{StateDir: dir, ID: childID},
		)
		newChildID := identifier.MustNewSessionID()
		f.journal(dir, rootID,
			transcriptFamilyDelegateFixture{DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID},
			transcriptFamilyDelegateFixture{DelegateID: "dlg-new", ChildID: newChildID, VisibleSessionID: rootID},
		)
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := lookup.revalidate(t.Context(), target, versions)
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)

		f2 := newTranscriptFamilyFixture(t)
		dir2 := f2.bucket(transcriptFamilyProjectA)
		root2 := identifier.MustNewSessionID()
		child2 := identifier.MustNewSessionID()
		f2.session(dir2, root2, schema.SessionMeta{Name: "root"})
		f2.session(dir2, child2, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: root2, JobTreeRootSessionID: root2,
		})
		f2.journal(dir2, root2, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-child", ChildID: child2, VisibleSessionID: root2,
		})
		entries2 := f2.installedEntries()
		lookup2 := newTranscriptFamilyLookup(entries2)
		t.Cleanup(lookup2.close)
		prepareTranscriptFamilyLookup(t, lookup2, 32)
		target2 := transcriptFamilyEntry(t, entries2, dir2, root2)
		versions2 := observeTranscriptVersions(t, lookup2, target2)
		if err := schema.TombstoneSessionMeta(dir2, child2, nil); err != nil {
			t.Fatal(err)
		}
		got, err = lookup2.revalidate(t.Context(), target2, versions2)
		requireTranscriptFamilyRefused(t, got, err)
	})

	t.Run("fresh re-resolve does not rescan installation", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		f.journal(dir, rootID, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID,
		})
		entries := f.installedEntries()
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		prepareTranscriptFamilyLookup(t, lookup, 32)
		target := transcriptFamilyEntry(t, entries, dir, rootID)
		versions := observeTranscriptVersions(t, lookup, target)
		f.rawJournal(dir, identifier.MustNewSessionID(), "not a journal added after preparation\n")
		got, err := lookup.revalidate(t.Context(), target, versions)
		if err != nil {
			t.Fatalf("fresh re-resolve rescanned installation: %v", err)
		}
		requireTranscriptFamily(t, got,
			transcriptFamilyMember{StateDir: dir, ID: rootID},
			transcriptFamilyMember{StateDir: dir, ID: childID},
		)
	})

	t.Run("unrelated uncertain journals", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		badRoot := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		f.journal(dir, rootID, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID,
		})
		entries := f.installedEntries()
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		prepareTranscriptFamilyLookup(t, lookup, 32)
		target := transcriptFamilyEntry(t, entries, dir, rootID)
		versions := observeTranscriptVersions(t, lookup, target)
		badPath := f.rawJournal(dir, badRoot, "not a journal\n")
		lookup.refresh(entries)
		prepareTranscriptFamilyLookup(t, lookup, 32)
		got, err := lookup.resolve(t.Context(), target)
		requireTranscriptFamilyRefused(t, got, err)
		got, err = lookup.revalidate(t.Context(), target, versions)
		requireTranscriptFamilyRefused(t, got, err)

		if err := os.Remove(badPath); err != nil {
			t.Fatal(err)
		}
		got, err = lookup.revalidate(t.Context(), target, versions)
		requireTranscriptFamilyRefused(t, got, err)
		ready, err := lookup.prepare(t.Context(), 8)
		if err != nil || !ready {
			t.Fatalf("prepare retry: ready=%t err=%v", ready, err)
		}
		got, err = lookup.revalidate(t.Context(), target, versions)
		if err != nil {
			t.Fatalf("revalidate after preparation retry: %v", err)
		}
		requireTranscriptFamily(t, got,
			transcriptFamilyMember{StateDir: dir, ID: rootID},
			transcriptFamilyMember{StateDir: dir, ID: childID},
		)

		// A malformed journal in another canonical projects root is demonstrably disjoint.
		disjoint := newTranscriptFamilyFixture(t)
		dir1 := disjoint.bucket(transcriptFamilyProjectA)
		root1 := identifier.MustNewSessionID()
		child1 := identifier.MustNewSessionID()
		disjoint.session(dir1, root1, schema.SessionMeta{Name: "root"})
		disjoint.session(dir1, child1, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: root1, JobTreeRootSessionID: root1,
		})
		disjoint.journal(dir1, root1, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-child", ChildID: child1, VisibleSessionID: root1,
		})
		otherDir := filepath.Join(disjoint.root, "other-home", "projects", "project-c-0000000000")
		disjoint.session(otherDir, identifier.MustNewSessionID(), schema.SessionMeta{Name: "other"})
		disjoint.rawJournal(otherDir, identifier.MustNewSessionID(), "not a journal in another home\n")
		entriesDisjoint := append(
			transcriptFamilyEntriesForBuckets(t, dir1),
			transcriptFamilyEntriesForBuckets(t, otherDir)...,
		)
		lookupDisjoint := newTranscriptFamilyLookup(entriesDisjoint)
		t.Cleanup(lookupDisjoint.close)
		prepareTranscriptFamilyLookup(t, lookupDisjoint, 32)
		got, err = lookupDisjoint.resolve(t.Context(), transcriptFamilyEntry(t, entriesDisjoint, dir1, root1))
		if err != nil {
			t.Fatalf("disjoint malformed journal blocked progress: %v", err)
		}
		requireTranscriptFamily(t, got,
			transcriptFamilyMember{StateDir: dir1, ID: root1},
			transcriptFamilyMember{StateDir: dir1, ID: child1},
		)

		// A malformed journal naming a member cannot be ruled out, even with other content.
		named := newTranscriptFamilyFixture(t)
		namedDir := named.bucket(transcriptFamilyProjectA)
		namedRoot := identifier.MustNewSessionID()
		namedChild := identifier.MustNewSessionID()
		named.session(namedDir, namedRoot, schema.SessionMeta{Name: "root"})
		named.session(namedDir, namedChild, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: namedRoot, JobTreeRootSessionID: namedRoot,
		})
		named.journal(namedDir, namedRoot, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-child", ChildID: namedChild, VisibleSessionID: namedRoot,
		})
		named.rawJournal(namedDir, identifier.MustNewSessionID(), "garbage "+namedChild+"\n")
		namedEntries := named.installedEntries()
		namedLookup := newTranscriptFamilyLookup(namedEntries)
		t.Cleanup(namedLookup.close)
		prepareTranscriptFamilyLookup(t, namedLookup, 32)
		got, err = namedLookup.resolve(t.Context(), transcriptFamilyEntry(t, namedEntries, namedDir, namedRoot))
		requireTranscriptFamilyRefused(t, got, err)
	})

	t.Run("unreadable journal retry", func(t *testing.T) {
		// An unreadable journal blocks while uncertain, then a preparation retry clears it once gone.
		testperm.RequireUnreadablePathEnforced(t)
		busy := newTranscriptFamilyFixture(t)
		busyDir := busy.bucket(transcriptFamilyProjectA)
		busyRoot := identifier.MustNewSessionID()
		busyChild := identifier.MustNewSessionID()
		busy.session(busyDir, busyRoot, schema.SessionMeta{Name: "root"})
		busy.session(busyDir, busyChild, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: busyRoot, JobTreeRootSessionID: busyRoot,
		})
		busy.journal(busyDir, busyRoot, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-child", ChildID: busyChild, VisibleSessionID: busyRoot,
		})
		busyEntries := busy.installedEntries()
		busyLookup := newTranscriptFamilyLookup(busyEntries)
		t.Cleanup(busyLookup.close)
		prepareTranscriptFamilyLookup(t, busyLookup, 32)
		busyTarget := transcriptFamilyEntry(t, busyEntries, busyDir, busyRoot)
		versions := observeTranscriptVersions(t, busyLookup, busyTarget)
		busyPath := busy.rawJournal(busyDir, identifier.MustNewSessionID(), "busy journal\n")
		if err := os.Chmod(busyPath, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(busyPath, 0o600) })
		busyLookup.refresh(busyEntries)
		prepareTranscriptFamilyLookup(t, busyLookup, 32)
		got, err := busyLookup.resolve(t.Context(), busyTarget)
		requireTranscriptFamilyRefused(t, got, err)
		if err := os.Remove(busyPath); err != nil {
			t.Fatal(err)
		}
		if ready, err := busyLookup.prepare(t.Context(), 8); err != nil || !ready {
			t.Fatalf("busy prepare retry: ready=%t err=%v", ready, err)
		}
		got, err = busyLookup.revalidate(t.Context(), busyTarget, versions)
		if err != nil {
			t.Fatalf("revalidate after busy journal removal: %v", err)
		}
		requireTranscriptFamily(t, got,
			transcriptFamilyMember{StateDir: busyDir, ID: busyRoot},
			transcriptFamilyMember{StateDir: busyDir, ID: busyChild},
		)
	})

	t.Run("many non-project buckets", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := filepath.Join(f.root, "non-project-state-0000000000")
		rootID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		entries := transcriptFamilyEntriesForBuckets(t, dir)
		for i := 0; len(entries) <= 4096; i++ {
			entries = append(entries, hubcore.NewPastEntryFromMeta(
				schema.SessionMeta{ID: identifier.MustNewSessionID()},
				filepath.Join(f.root, fmt.Sprintf("other-bucket-%d-0000000000", i)),
			))
		}
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir, rootID))
		if err != nil {
			t.Fatal(err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir, ID: rootID})
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("many project entries", func(t *testing.T) {
		f2 := newTranscriptFamilyFixture(t)
		dir2 := f2.bucket(transcriptFamilyProjectA)
		root2 := identifier.MustNewSessionID()
		f2.session(dir2, root2, schema.SessionMeta{Name: "root"})
		projectsRoot := filepath.Dir(dir2)
		for i := 0; i <= 4096; i++ {
			path := filepath.Join(projectsRoot, fmt.Sprintf("not-a-project-%d", i))
			file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			if err := file.Close(); err != nil {
				t.Fatal(err)
			}
		}
		entries := transcriptFamilyEntriesForBuckets(t, dir2)
		before := snapshotTranscriptFamilyTree(t, dir2)
		got, err := resolveTranscriptFamily(t.Context(), entries, transcriptFamilyEntry(t, entries, dir2, root2))
		if err != nil {
			t.Fatal(err)
		}
		requireTranscriptFamily(t, got, transcriptFamilyMember{StateDir: dir2, ID: root2})
		requireTranscriptFamilyTreeUnchanged(t, before, dir2)
	})

	t.Run("cancelled context", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		entries := f.installedEntries()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		got, err := resolveTranscriptFamily(ctx, entries, transcriptFamilyEntry(t, entries, dir, rootID))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled resolve error = %v, want context.Canceled; members=%v", err, transcriptFamilyPairs(got))
		}
	})
}

func TestResolveTranscriptFamilyBoundedReads(t *testing.T) {
	validFamily := func(t *testing.T) (*transcriptFamilyFixture, string, string, string, *transcriptFamilyVersion, *transcriptFamilyLookup, hubcore.PastEntry) {
		t.Helper()
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		childID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		f.session(dir, childID, schema.SessionMeta{
			IsSubagent: true, ParentSessionID: rootID, JobTreeRootSessionID: rootID,
		})
		f.journal(dir, rootID, transcriptFamilyDelegateFixture{
			DelegateID: "dlg-child", ChildID: childID, VisibleSessionID: rootID,
		})
		entries := f.installedEntries()
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		prepareTranscriptFamilyLookup(t, lookup, 32)
		target := transcriptFamilyEntry(t, entries, dir, rootID)
		return f, dir, rootID, childID, observeTranscriptVersions(t, lookup, target), lookup, target
	}

	rewriteMeta := func(t *testing.T, dir, id string, mutate func(*schema.SessionMeta)) {
		t.Helper()
		meta, err := schema.LoadSessionMeta(dir, id)
		if err != nil {
			t.Fatal(err)
		}
		mutate(&meta)
		data, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(schema.SessionMetaPath(dir, id), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("owner advances before a new attempt", func(t *testing.T) {
		_, dir, rootID, childID, _, lookup, target := validFamily(t)
		rewriteMeta(t, dir, rootID, func(meta *schema.SessionMeta) {
			meta.Name = strings.Repeat("x", 8<<20)
			meta.Revision++
			meta.UpdatedAt = meta.UpdatedAt.Add(time.Minute)
		})
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := lookup.resolve(t.Context(), target)
		if err != nil {
			t.Fatal(err)
		}
		requireTranscriptFamily(t, got,
			transcriptFamilyMember{StateDir: dir, ID: rootID},
			transcriptFamilyMember{StateDir: dir, ID: childID},
		)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("stale metadata updated at", func(t *testing.T) {
		_, dir, _, childID, versions, lookup, target := validFamily(t)
		rewriteMeta(t, dir, childID, func(meta *schema.SessionMeta) {
			meta.UpdatedAt = meta.UpdatedAt.Add(time.Minute)
		})
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := lookup.revalidate(t.Context(), target, versions)
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("stale metadata revision", func(t *testing.T) {
		_, dir, rootID, _, versions, lookup, target := validFamily(t)
		rewriteMeta(t, dir, rootID, func(meta *schema.SessionMeta) {
			meta.Revision++
		})
		before := snapshotTranscriptFamilyTree(t, dir)
		got, err := lookup.revalidate(t.Context(), target, versions)
		requireTranscriptFamilyRefused(t, got, err)
		requireTranscriptFamilyTreeUnchanged(t, before, dir)
	})

	t.Run("metadata FIFO", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		entries := transcriptFamilyEntriesForBuckets(t, dir)
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		metaPath := schema.SessionMetaPath(dir, rootID)
		if err := os.Remove(metaPath); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(metaPath, 0o600); err != nil {
			t.Fatal(err)
		}
		result := lookup.readMeta(transcriptFamilyEntry(t, entries, dir, rootID))
		if result.err == nil || !errors.Is(result.err, errTranscriptFamilyUncertain) {
			t.Fatalf("readMeta on FIFO error = %v, want uncertain refusal", result.err)
		}
	})

	t.Run("sessions directory FIFO", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		entries := transcriptFamilyEntriesForBuckets(t, dir)
		sessions := schema.SessionsDir(dir)
		if err := os.Rename(sessions, filepath.Join(dir, "sessions-real")); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(sessions, 0o600); err != nil {
			t.Fatal(err)
		}
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		ready, err := lookup.prepare(t.Context(), 32)
		if err == nil || ready {
			t.Fatalf("prepare on FIFO sessions path: ready=%t err=%v", ready, err)
		}
	})

	t.Run("sessions directory alias", func(t *testing.T) {
		f := newTranscriptFamilyFixture(t)
		dir := f.bucket(transcriptFamilyProjectA)
		rootID := identifier.MustNewSessionID()
		f.session(dir, rootID, schema.SessionMeta{Name: "root"})
		entries := transcriptFamilyEntriesForBuckets(t, dir)
		sessions := schema.SessionsDir(dir)
		realSessions := filepath.Join(dir, "sessions-real")
		if err := os.Rename(sessions, realSessions); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realSessions, sessions); err != nil {
			t.Fatal(err)
		}
		lookup := newTranscriptFamilyLookup(entries)
		t.Cleanup(lookup.close)
		ready, err := lookup.prepare(t.Context(), 32)
		if err == nil || ready {
			t.Fatalf("prepare on aliased sessions path: ready=%t err=%v", ready, err)
		}
	})

	t.Run("no cross-call metadata journal retention", func(t *testing.T) {
		_, dir, rootID, childID, versions, lookup, target := validFamily(t)
		if len(lookup.metas) != 0 || len(lookup.journals) != 0 {
			t.Fatal("lookup retained member metadata or journals after resolve")
		}
		got, err := lookup.revalidate(t.Context(), target, versions)
		if err != nil {
			t.Fatalf("revalidate: %v", err)
		}
		requireTranscriptFamily(t, got,
			transcriptFamilyMember{StateDir: dir, ID: rootID},
			transcriptFamilyMember{StateDir: dir, ID: childID},
		)
		if len(lookup.metas) != 0 || len(lookup.journals) != 0 {
			t.Fatal("lookup retained member metadata or journals after revalidate")
		}
	})
}
