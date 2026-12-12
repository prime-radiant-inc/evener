package hubcore

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/afero"
)

// beginSessionTreeStore is the session-tree fence entry point a single-session
// ACP delete needs. It is an interface rather than a direct call so this RED
// can pin the exact signature before the method exists.
type beginSessionTreeStore interface {
	BeginSessionTree(projectID, rootThreadID string, targets []DeletionTarget) (DeletionRecord, error)
}

// deletingSessionStore reads the in-progress generation governing one session,
// root or member, so a retry can resume a whole tree after the root's metadata
// is already gone.
type deletingSessionStore interface {
	DeletingSession(threadID string) (DeletionRecord, bool)
}

func deletionRecordingRootThreadID(t *testing.T, record DeletionRecord) string {
	t.Helper()
	field := reflect.ValueOf(record).FieldByName("RootThreadID")
	if !field.IsValid() {
		t.Fatalf("DeletionRecord has no RootThreadID field")
	}
	return field.String()
}

func deletionRecordWithRootThreadID(t *testing.T, record DeletionRecord, rootThreadID string) DeletionRecord {
	t.Helper()
	field := reflect.ValueOf(&record).Elem().FieldByName("RootThreadID")
	if !field.IsValid() {
		t.Fatalf("DeletionRecord has no RootThreadID field")
	}
	field.SetString(rootThreadID)
	return record
}

// TestDeletionRecordRootThreadIDShape pins the durable root identity a
// session-tree generation carries: an omitted field is the empty root, and a
// set root serializes as root_thread_id.
func TestDeletionRecordRootThreadIDShape(t *testing.T) {
	field, ok := reflect.TypeFor[DeletionRecord]().FieldByName("RootThreadID")
	if !ok {
		t.Fatalf("DeletionRecord has no RootThreadID field; want a string field tagged `json:\"root_thread_id,omitempty\"`")
	}
	if field.Type.Kind() != reflect.String {
		t.Fatalf("DeletionRecord.RootThreadID kind = %s, want string", field.Type.Kind())
	}
	if tag := field.Tag.Get("json"); tag != "root_thread_id,omitempty" {
		t.Fatalf("DeletionRecord.RootThreadID json tag = %q, want %q", tag, "root_thread_id,omitempty")
	}

	record := DeletionRecord{
		ProjectID:   "project-delete-0123456789",
		Generation:  1,
		State:       DeletionStateDeleting,
		SessionOnly: true,
		Targets:     []DeletionTarget{deletionTestTarget()},
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "root_thread_id") {
		t.Fatalf("record with an empty root serialized %s, want the field omitted", raw)
	}

	const root = "02wMz5Txv1C3Hut0M8GCeC"
	record = deletionRecordWithRootThreadID(t, record, root)
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if got := decoded["root_thread_id"]; got != root {
		t.Fatalf("serialized root_thread_id = %v, want %q", got, root)
	}
}

// TestDeletionStoreBeginSessionTreeFencesEveryTarget pins the multi-target
// session generation: it fences the root and its children as one session-only
// record, retries reuse it, DeletingSession finds it by root, and a completed
// tree leaves nothing in progress.
func TestDeletionStoreBeginSessionTreeFencesEveryTarget(t *testing.T) {
	store := newMemDeletionStore(t)
	begin, ok := any(store).(beginSessionTreeStore)
	if !ok {
		t.Fatalf("DeletionStore does not implement BeginSessionTree(projectID, rootThreadID string, targets []DeletionTarget)")
	}
	finder, ok := any(store).(deletingSessionStore)
	if !ok {
		t.Fatalf("DeletionStore does not implement DeletingSession(threadID string) (DeletionRecord, bool)")
	}

	const projectID = "project-delete-0123456789"
	const root = "02wMz5Txv1C3Hut0M8GCeC"
	const childA = "02wMz5Txv1C3Hut0M8GCeD"
	const childB = "02wMz5Txv1C3Hut0M8GCeE"
	targets := []DeletionTarget{
		{Ref: "local:" + childB, ThreadID: childB},
		{Ref: "local:" + root, ThreadID: root},
		{Ref: "local:" + childA, ThreadID: childA},
	}
	record, err := begin.BeginSessionTree(projectID, root, targets)
	if err != nil {
		t.Fatalf("BeginSessionTree: %v", err)
	}
	if !record.SessionOnly || record.WholeProject {
		t.Fatalf("BeginSessionTree = %+v, want one session-only record", record)
	}
	if len(record.Targets) != len(targets) {
		t.Fatalf("BeginSessionTree targets = %+v, want all %d", record.Targets, len(targets))
	}
	if got := deletionRecordingRootThreadID(t, record); got != root {
		t.Fatalf("BeginSessionTree RootThreadID = %q, want %q", got, root)
	}
	retry, err := begin.BeginSessionTree(projectID, root, targets)
	if err != nil {
		t.Fatalf("retry BeginSessionTree: %v", err)
	}
	if retry.Generation != record.Generation {
		t.Fatalf("retry generation = %d, want the in-progress %d", retry.Generation, record.Generation)
	}
	found, ok := finder.DeletingSession(root)
	if !ok || found.Generation != record.Generation || found.State != DeletionStateDeleting {
		t.Fatalf("DeletingSession(%s) = %+v, %v; want the in-progress tree", root, found, ok)
	}
	if _, ok := store.DeletingProject(projectID); ok {
		t.Fatal("DeletingProject resumed a session-only tree generation")
	}
	if err := store.MarkDeleted(record.ProjectID, record.Generation); err != nil {
		t.Fatalf("MarkDeleted: %v", err)
	}
	if found, ok := finder.DeletingSession(root); ok {
		t.Fatalf("completed tree still reports in progress: %+v", found)
	}
}

// TestDeletionStoreSessionTreeSnapshotValidation pins the durable shape
// validation: a multi-target whole-project generation is unchanged, a
// multi-target SessionOnly generation is refused without a root, and accepted
// and round-tripped with one.
func TestDeletionStoreSessionTreeSnapshotValidation(t *testing.T) {
	const projectID = "project-delete-0123456789"
	const root = "02wMz5Txv1C3Hut0M8GCeC"
	targets := []DeletionTarget{
		{Ref: "local:" + root, ThreadID: root},
		{Ref: "local:" + deletionStoreTestThreadID, ThreadID: deletionStoreTestThreadID},
	}

	projectRecord := DeletionRecord{
		ProjectID:    projectID,
		Generation:   1,
		State:        DeletionStateDeleting,
		WholeProject: true,
		Targets:      targets,
	}
	if _, err := saveDeletionSnapshotFS(afero.NewMemMapFs(), "/state", deletionSnapshot{Version: deletionSnapshotVersion, Records: []DeletionRecord{projectRecord}}, deletionStoreFaults{}); err != nil {
		t.Fatalf("multi-target whole-project record was refused: %v", err)
	}

	sessionRecord := DeletionRecord{
		ProjectID:   projectID,
		Generation:  1,
		State:       DeletionStateDeleting,
		SessionOnly: true,
		Targets:     targets,
	}
	if _, err := saveDeletionSnapshotFS(afero.NewMemMapFs(), "/state", deletionSnapshot{Version: deletionSnapshotVersion, Records: []DeletionRecord{sessionRecord}}, deletionStoreFaults{}); err == nil {
		t.Fatal("a multi-target session-only record without a root was accepted")
	}

	sessionRecord = deletionRecordWithRootThreadID(t, sessionRecord, root)
	fs := afero.NewMemMapFs()
	if _, err := saveDeletionSnapshotFS(fs, "/state", deletionSnapshot{Version: deletionSnapshotVersion, Records: []DeletionRecord{sessionRecord}}, deletionStoreFaults{}); err != nil {
		t.Fatalf("a multi-target session-only record with a root was refused: %v", err)
	}
	loaded, err := loadDeletionSnapshotFS(fs, "/state")
	if err != nil {
		t.Fatalf("reload the session tree generation: %v", err)
	}
	if len(loaded.Records) != 1 {
		t.Fatalf("loaded %d records, want the one session tree generation", len(loaded.Records))
	}
	if got := deletionRecordingRootThreadID(t, loaded.Records[0]); got != root {
		t.Fatalf("reloaded RootThreadID = %q, want %q", got, root)
	}
}
