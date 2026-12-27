package hub

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpdiag"
)

// writeACPDelegateJournalBatch records the committed descriptors of the ACP
// children a root's worker created. The child sessions are real (their own
// archives exist), so the delete paths reach them both through PastIndex and
// through agent.SessionOwnedDelegateIDs.
func writeACPDelegateJournalBatch(t *testing.T, stateDir, rootID string, childIDs []string) {
	t.Helper()
	events := make([]string, 0, len(childIDs))
	for i, childID := range childIDs {
		events = append(events, fmt.Sprintf(
			`{"kind":"delegate_created","seq":%d,"delegate_id":%q,"created":{"descriptor":{"child_session_id":%q,"transcript_ref":%q,"owner_session_id":%q,"task":"delegated work","agent_type":"acp","acp_harness":"fixture","resumable":true,"config":{}}}}`,
			i+1, fmt.Sprintf("dlg-child-%d", i), childID, "local:"+childID, rootID))
	}
	journal := `{"version":1}` + "\n" + `{"events":[` + strings.Join(events, ",") + `]}` + "\n"
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create the delegate journal directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(journal), 0o600); err != nil {
		t.Fatalf("write the delegate journal: %v", err)
	}
}

// acpDeleteProject is one project directory holding an ACP root and its owned
// ACP children, each with a real session archive and a real claimed vendor
// process group.
type acpDeleteProject struct {
	root     string
	stateDir string
	project  identifier.Project
	parentID string
	childIDs []string
}

func buildACPDeleteProject(t *testing.T, childCount int) acpDeleteProject {
	t.Helper()
	root := t.TempDir()
	projectDir := filepath.Join(root, "work")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "projects", project.ID)
	parentID := writeACPRoot(t, stateDir, projectDir)
	childIDs := make([]string, 0, childCount)
	for i := range childCount {
		childID := identifier.MustNewSessionID()
		child, err := acpbridge.Open(stateDir, childID, "fixture", projectDir, acpbridge.WithChild(acpbridge.ChildLineage{
			ParentSessionID:      parentID,
			JobTreeRootSessionID: parentID,
			ACPHarness:           "fixture",
			Name:                 fmt.Sprintf("child-%d", i),
		}))
		if err != nil {
			t.Fatalf("open ACP child %d: %v", i, err)
		}
		if err := child.Close(); err != nil {
			t.Fatalf("close ACP child %d: %v", i, err)
		}
		childIDs = append(childIDs, childID)
	}
	writeACPDelegateJournalBatch(t, stateDir, parentID, childIDs)
	past := closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	if _, err := past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	return acpDeleteProject{root: root, stateDir: stateDir, project: project, parentID: parentID, childIDs: childIDs}
}

func (p acpDeleteProject) cfg(t *testing.T, past *hubcore.PastIndex) hubcore.WebConfig {
	t.Helper()
	return hubcore.WebConfig{
		HubStateRoot: p.root,
		StateDir:     p.root,
		RunDir:       t.TempDir(),
		Past:         past,
		Roster:       hubcore.NewRosterWithEntries(),
	}
}

func (p acpDeleteProject) past(t *testing.T) *hubcore.PastIndex {
	t.Helper()
	return newRebuiltPastIndex(t, filepath.Join(p.root, "projects", "*"))
}

func (p acpDeleteProject) startVendors(t *testing.T) map[string]*vendorProcess {
	t.Helper()
	ids := append([]string{p.parentID}, p.childIDs...)
	vendors := make(map[string]*vendorProcess, len(ids))
	for _, id := range ids {
		cmd := startVendorGroupTestProcess(t)
		saveTestVendorGroup(t, p.stateDir, id, cmd)
		vendors[id] = cmd
	}
	return vendors
}

func (p acpDeleteProject) requireTargetsDeleted(t *testing.T, store *hubcore.DeletionStore, ids ...string) {
	t.Helper()
	for _, id := range ids {
		state, ok := store.TargetState(localAppRef(id), id)
		if !ok || state != hubcore.DeletionStateDeleted {
			t.Fatalf("target %s state = %q, %v; want deleted", id, state, ok)
		}
	}
}

func deletedIDSet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// requireAllVendorGroupsEnded pins that every claimed vendor group in the
// subtree was signaled, not merely that its session directory was unlinked.
func requireAllVendorGroupsEnded(t *testing.T, stateDir string, vendors map[string]*vendorProcess) {
	t.Helper()
	for id, cmd := range vendors {
		requireVendorGroupEnded(t, stateDir, id, cmd)
	}
}

// TestSessionDeleteReapsACPSubtreeVendorGroups pins the single-session ACP
// tree delete: the root's delete discovers its owned children, fences the whole
// subtree, reaps every claimed vendor group, and removes every target. Today
// only the root is a target, so the child's process and claim survive.
func TestSessionDeleteReapsACPSubtreeVendorGroups(t *testing.T) {
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	fixture := buildACPDeleteProject(t, 1)
	childID := fixture.childIDs[0]
	vendors := fixture.startVendors(t)
	web := NewWebServer(fixture.cfg(t, fixture.past(t)))

	response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(fixture.parentID), IncludeChildren: true})
	if err != nil {
		t.Fatalf("delete ACP root: %v", err)
	}
	requireAllVendorGroupsEnded(t, fixture.stateDir, vendors)
	if len(response.Skipped) != 0 {
		t.Fatalf("ACP subtree delete skipped %+v, want every target removed", response.Skipped)
	}
	deleted := deletedIDSet(response.Deleted)
	for _, id := range []string{fixture.parentID, childID} {
		if !deleted[id] {
			t.Fatalf("ACP subtree delete removed %v, want the root %s and child %s", response.Deleted, fixture.parentID, childID)
		}
	}
	for _, id := range []string{fixture.parentID, childID} {
		if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, id)); !os.IsNotExist(err) {
			t.Fatalf("metadata for %s survived the subtree delete: %v", id, err)
		}
	}
	fixture.requireTargetsDeleted(t, web.cfg.DeletionStore, fixture.parentID, childID)
	if records := web.cfg.DeletionStore.Deleting(); len(records) != 0 {
		t.Fatalf("completed subtree delete left %+v in progress", records)
	}
}

// TestProjectDeleteReapsVendorGroupsBeforeUnlink pins the whole-project
// preflight: every target's vendor group is reaped before any target's files
// are unlinked. The removal hook records whether a vendor was still running
// when the first artifact went away, which is exactly the leak today.
func TestProjectDeleteReapsVendorGroupsBeforeUnlink(t *testing.T) {
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	fixture := buildACPDeleteProject(t, 2)
	vendors := fixture.startVendors(t)
	web := NewWebServer(fixture.cfg(t, fixture.past(t)))

	oldRemoveFile := removeProjectSessionFile
	oldRemoveDir := removeProjectSessionDir
	firstRemovalSeen := false
	firstRemovalSawLiveVendor := false
	watch := func() {
		if firstRemovalSeen {
			return
		}
		firstRemovalSeen = true
		for _, vendor := range vendors {
			if vendor.alive() {
				firstRemovalSawLiveVendor = true
			}
		}
	}
	removeProjectSessionFile = func(path string) error {
		watch()
		return oldRemoveFile(path)
	}
	removeProjectSessionDir = func(path string) error {
		watch()
		return oldRemoveDir(path)
	}
	t.Cleanup(func() {
		removeProjectSessionFile = oldRemoveFile
		removeProjectSessionDir = oldRemoveDir
	})

	response, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
		Key:        fixture.project.ID,
		WorkingDir: fixture.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("project delete: %v", err)
	}
	if !firstRemovalSeen {
		t.Fatalf("project delete unlinked nothing; skipped %+v", response.Skipped)
	}
	if firstRemovalSawLiveVendor {
		t.Fatal("project delete unlinked a target while an ACP vendor group was still running")
	}
	requireAllVendorGroupsEnded(t, fixture.stateDir, vendors)
	if len(response.Skipped) != 0 {
		t.Fatalf("project delete skipped %+v, want every target removed", response.Skipped)
	}
	fixture.requireTargetsDeleted(t, web.cfg.DeletionStore, fixture.parentID, fixture.childIDs[0], fixture.childIDs[1])
}

// sealVendorClaim makes one vendor claim unreadable so strict preflight cannot
// confirm or end the group. The host must enforce the denial for the branch to
// be reachable.
func sealVendorClaim(t *testing.T, stateDir, sessionID string) {
	t.Helper()
	testperm.RequireUnreadablePathEnforced(t)
	dir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	claim := filepath.Join(dir, "acp-vendor-group.json")
	if err := os.Chmod(claim, 0o000); err != nil {
		t.Fatalf("seal vendor claim for %s: %v", sessionID, err)
	}
	t.Cleanup(func() { _ = os.Chmod(claim, 0o600) })
}

func requireEveryTargetIntact(t *testing.T, stateDir string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := os.Stat(schema.SessionMetaPath(stateDir, id)); err != nil {
			t.Fatalf("preflight failure removed metadata for %s: %v", id, err)
		}
	}
}

// TestSessionDeleteUnreadableVendorClaimRemovesNothing pins the strict
// preflight failure for a single-session tree delete: an unreadable claim fails
// the delete before any target is unlinked and releases the fence, so the
// session stays resumable and no process is left half-handled.
func TestSessionDeleteUnreadableVendorClaimRemovesNothing(t *testing.T) {
	fixture := buildACPDeleteProject(t, 1)
	childID := fixture.childIDs[0]
	fixture.startVendors(t)
	sealVendorClaim(t, fixture.stateDir, childID)
	web := NewWebServer(fixture.cfg(t, fixture.past(t)))

	response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(fixture.parentID), IncludeChildren: true})
	if err != nil {
		t.Fatalf("delete with an unreadable vendor claim: %v", err)
	}
	if len(response.Deleted) != 0 {
		t.Fatalf("preflight failure deleted %v, want no target", response.Deleted)
	}
	if len(response.Skipped) == 0 {
		t.Fatal("preflight failure reported no skipped target")
	}
	requireEveryTargetIntact(t, fixture.stateDir, fixture.parentID, childID)
	if records := web.cfg.DeletionStore.Deleting(); len(records) != 0 {
		t.Fatalf("preflight failure left the fence %+v in progress, want it abandoned", records)
	}
}

// TestProjectDeleteUnreadableVendorClaimRemovesNothing pins the same preflight
// contract for a whole-project delete: zero targets unlinked, the fence
// abandoned, and every project session still intact.
func TestProjectDeleteUnreadableVendorClaimRemovesNothing(t *testing.T) {
	fixture := buildACPDeleteProject(t, 1)
	childID := fixture.childIDs[0]
	fixture.startVendors(t)
	sealVendorClaim(t, fixture.stateDir, childID)
	web := NewWebServer(fixture.cfg(t, fixture.past(t)))

	response, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
		Key:        fixture.project.ID,
		WorkingDir: fixture.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("project delete with an unreadable vendor claim: %v", err)
	}
	if len(response.Deleted) != 0 {
		t.Fatalf("preflight failure deleted %v, want no target", response.Deleted)
	}
	if len(response.Skipped) == 0 {
		t.Fatal("preflight failure reported no skipped target")
	}
	requireEveryTargetIntact(t, fixture.stateDir, fixture.parentID, childID)
	if records := web.cfg.DeletionStore.Deleting(); len(records) != 0 {
		t.Fatalf("preflight failure left the fence %+v in progress, want it abandoned", records)
	}
}

// sessionIDFromRemovalPath names the session a removal path belongs to, for
// recording the unlink order children-first/parent-last.
func sessionIDFromRemovalPath(path string, ids []string) string {
	base := filepath.Base(path)
	for _, id := range ids {
		if base == id || strings.HasPrefix(base, id+".") {
			return id
		}
	}
	return ""
}

// TestProjectDeleteResumeUnlinksChildrenBeforeParent pins both halves of the
// two-phase project delete: a failure after the first child unlinked keeps the
// deleting state, and the startup resume unlinks the remaining children before
// the parent, then marks the generation deleted.
func TestProjectDeleteResumeUnlinksChildrenBeforeParent(t *testing.T) {
	fixture := buildACPDeleteProject(t, 2)
	parentID := fixture.parentID
	children := fixture.childIDs
	allIDs := append([]string{parentID}, children...)

	cfg := fixture.cfg(t, fixture.past(t))
	web := NewWebServer(cfg)

	var order []string
	recordOrder := func(path string) {
		id := sessionIDFromRemovalPath(path, allIDs)
		if id != "" && !slices.Contains(order, id) {
			order = append(order, id)
		}
	}
	requireChildrenFirst := func(attempt string) {
		t.Helper()
		parentAt := slices.Index(order, parentID)
		if parentAt < 0 {
			return
		}
		for _, childID := range children {
			if at := slices.Index(order, childID); at < 0 || at > parentAt {
				t.Fatalf("%s unlink order = %v, want every child before the parent", attempt, order)
			}
		}
	}

	injected := errors.New("stop deletion after the first child unlinked")
	fail := true
	oldRemoveFile := removeProjectSessionFile
	oldRemoveDir := removeProjectSessionDir
	removeProjectSessionFile = func(path string) error {
		recordOrder(path)
		return oldRemoveFile(path)
	}
	removeProjectSessionDir = func(path string) error {
		recordOrder(path)
		if fail && filepath.Base(path) == children[1] {
			return injected
		}
		return oldRemoveDir(path)
	}
	t.Cleanup(func() {
		removeProjectSessionFile = oldRemoveFile
		removeProjectSessionDir = oldRemoveDir
	})

	params := appwire.ProjectDeleteParams{Key: fixture.project.ID, WorkingDir: fixture.project.CanonicalPath}
	if _, err := dispatchProjectDelete(t, web, params); err != nil {
		t.Fatalf("first project delete: %v", err)
	}
	requireChildrenFirst("first attempt")
	store, err := hubcore.NewDeletionStore(fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	record, ok := store.DeletingProject(fixture.project.ID)
	if !ok || record.State != hubcore.DeletionStateDeleting {
		t.Fatalf("mid-unlink failure state = %+v, %v; want a deleting generation", record, ok)
	}
	if _, err := os.Stat(filepath.Join(fixture.stateDir, "sessions", children[1])); err != nil {
		t.Fatalf("the failing child's session directory must survive for the resume: %v", err)
	}

	fail = false

	resumedPast := fixture.past(t)
	_ = NewWebServer(hubcore.WebConfig{
		HubStateRoot: fixture.root,
		StateDir:     fixture.root,
		RunDir:       cfg.RunDir,
		Past:         resumedPast,
		Roster:       hubcore.NewRosterWithEntries(),
	})
	store, err = hubcore.NewDeletionStore(fixture.root)
	if err != nil {
		t.Fatal(err)
	}
	fixture.requireTargetsDeleted(t, store, allIDs...)
	requireChildrenFirst("resumed attempt")
	for _, id := range allIDs {
		if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, id)); !os.IsNotExist(err) {
			t.Fatalf("resumed delete left metadata for %s: %v", id, err)
		}
	}
	if at := slices.Index(order, parentID); at < 0 {
		t.Fatalf("resume never unlinked the parent's remaining artifacts; order=%v", order)
	}
}

// TestSessionDeleteRetryAfterParentMetadataGone pins sessionDelete's gate order:
// a committed multi-target SessionOnly tree record is resumed even though the
// root's metadata is already gone, and the remaining children are unlinked
// before the root. Today the store rejects the record and Past.Find decides the
// outcome.
func TestSessionDeleteRetryAfterParentMetadataGone(t *testing.T) {
	fixture := buildACPDeleteProject(t, 2)
	parentID := fixture.parentID
	children := fixture.childIDs
	allIDs := append([]string{parentID}, children...)

	// The first attempt already removed the parent's metadata; only the
	// children and the root's remaining artifacts are left.
	if err := os.Remove(schema.SessionMetaPath(fixture.stateDir, parentID)); err != nil {
		t.Fatal(err)
	}
	past := fixture.past(t)
	if _, ok := past.Find(parentID); ok {
		t.Fatal("fixture still indexes the removed parent metadata")
	}

	// Build the web server before writing the durable record so its startup
	// recovery cannot resume it: this test exercises sessionDelete's own
	// DeletingSession gate.
	web := NewWebServer(hubcore.WebConfig{
		HubStateRoot: t.TempDir(),
		StateDir:     fixture.root,
		Past:         past,
		Roster:       hubcore.NewRosterWithEntries(),
	})

	targets := make([]string, 0, len(allIDs))
	for _, id := range allIDs {
		targets = append(targets, fmt.Sprintf(`{"ref":%q,"thread_id":%q}`, localAppRef(id), id))
	}
	state := fmt.Sprintf(`{"version":1,"records":[{"project_id":%q,"generation":1,"state":"deleting","session_only":true,"root_thread_id":%q,"targets":[%s]}]}`,
		fixture.project.ID, parentID, strings.Join(targets, ","))
	statePath := filepath.Join(fixture.root, "deletions", "state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	store, storeErr := hubcore.NewDeletionStore(fixture.root)
	web.cfg.DeletionStore = store
	web.deletionStoreErr = storeErr

	var order []string
	recordOrder := func(id string) {
		if id != "" && !slices.Contains(order, id) {
			order = append(order, id)
		}
	}
	oldRemoveFile := removeProjectSessionFile
	oldRemoveDir := removeProjectSessionDir
	removeProjectSessionFile = func(path string) error {
		recordOrder(sessionIDFromRemovalPath(path, allIDs))
		return oldRemoveFile(path)
	}
	removeProjectSessionDir = func(path string) error {
		recordOrder(sessionIDFromRemovalPath(path, allIDs))
		return oldRemoveDir(path)
	}
	t.Cleanup(func() {
		removeProjectSessionFile = oldRemoveFile
		removeProjectSessionDir = oldRemoveDir
	})

	response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(parentID)})
	if storeErr != nil {
		t.Fatalf("load the committed session tree record: %v", storeErr)
	}
	if err != nil {
		t.Fatalf("retry session tree delete: %v", err)
	}
	if len(response.Skipped) != 0 {
		t.Fatalf("retry skipped %+v, want the remaining children removed", response.Skipped)
	}
	for _, id := range children {
		if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, id)); !os.IsNotExist(err) {
			t.Fatalf("retry left child %s metadata: %v", id, err)
		}
	}
	fixture.requireTargetsDeleted(t, store, allIDs...)
	parentAt := slices.Index(order, parentID)
	if parentAt < 0 {
		t.Fatalf("retry never unlinked the parent's remaining artifacts; order=%v", order)
	}
	for _, childID := range children {
		if at := slices.Index(order, childID); at < 0 || at > parentAt {
			t.Fatalf("retry unlink order = %v, want every child before the parent", order)
		}
	}
}

func TestSessionDeleteRemovesHarnessFailure(t *testing.T) {
	fixture := buildACPDeleteProject(t, 0)
	failure := acpdiag.Diagnostic{ID: "fixture", Time: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), Class: acpdiag.ClassTimedOut, Error: "exited"}
	if err := acpbridge.SaveHarnessFailure(fixture.stateDir, fixture.parentID, failure); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(fixture.cfg(t, fixture.past(t)))
	if _, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(fixture.parentID)}); err != nil {
		t.Fatalf("delete ACP root: %v", err)
	}
	if _, found, err := acpbridge.LoadHarnessFailure(fixture.stateDir, fixture.parentID); err != nil || found {
		t.Fatalf("harness failure after delete: found=%t err=%v", found, err)
	}
}
