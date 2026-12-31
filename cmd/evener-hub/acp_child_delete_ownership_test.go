package hub

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/identifier"
)

// metaLessACPChildProject is a project whose crashed ACP root has one delegated
// child that crashed before its session files were written: the journal names
// the child and the child's vendor group is still claimed, but no meta.json
// exists for it.
type metaLessACPChildProject struct {
	root      string
	stateDir  string
	project   identifier.Project
	parentID  string
	childID   string
	child     *vendorProcess
	unrelated string
	lively    *vendorProcess
}

func buildMetaLessACPChildProject(t *testing.T) metaLessACPChildProject {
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
	childID := identifier.MustNewSessionID()
	writeACPDelegateJournal(t, stateDir, parentID, childID, "dlg-child")
	if _, err := os.Stat(schema.SessionMetaPath(stateDir, childID)); !os.IsNotExist(err) {
		t.Fatalf("fixture child already has metadata: %v", err)
	}
	childVendor := startVendorGroupTestProcess(t)
	saveTestVendorGroup(t, stateDir, childID, childVendor)

	// An unrelated live daemon keeps the roster from establishing global
	// absence, so a meta-less session cannot be treated as unowned merely
	// because the roster has no row for it.
	unrelatedID := identifier.MustNewSessionID()
	unrelatedVendor := startVendorGroupTestProcess(t)
	return metaLessACPChildProject{
		root: root, stateDir: stateDir, project: project,
		parentID: parentID, childID: childID, child: childVendor,
		unrelated: unrelatedID, lively: unrelatedVendor,
	}
}

func (p metaLessACPChildProject) cfg(t *testing.T) hubcore.WebConfig {
	t.Helper()
	roster := hubcore.NewRosterWithEntries(
		hubcore.LiveEntry{PID: 4242, SessionID: p.parentID, StateDir: p.stateDir, Crashed: true},
		hubcore.LiveEntry{PID: 4243, SessionID: p.unrelated, StateDir: t.TempDir(), Protocol: appwire.ProtocolVersion},
	)
	return hubcore.WebConfig{
		HubStateRoot: p.root,
		StateDir:     p.root,
		RunDir:       t.TempDir(),
		Past:         newRebuiltPastIndex(t, filepath.Join(p.root, "projects", "*")),
		Roster:       roster,
	}
}

// requireMetaLessChildReaped pins the child's vendor group ended and its claim
// retired, which only a delete that discovered the journal child can do.
func requireMetaLessChildReaped(t *testing.T, fixture metaLessACPChildProject) {
	t.Helper()
	requireVendorGroupEnded(t, fixture.stateDir, fixture.childID, fixture.child)
	if !fixture.lively.alive() {
		t.Fatal("deleting the project signaled the unrelated live daemon's vendor group")
	}
	if _, err := os.Stat(filepath.Join(fixture.stateDir, "sessions", fixture.childID)); !os.IsNotExist(err) {
		t.Fatalf("meta-less child's session directory survived the delete: %v", err)
	}
}

// TestProjectDeleteDiscoversMetaLessACPChild pins the fresh whole-project path:
// a crashed ACP root's meta-less pre-spawn-crash child is discovered through
// agent.SessionOwnedDelegateIDs, ownership-checked as an offline parent's
// child even while an unrelated daemon runs, and its vendor group is reaped.
func TestProjectDeleteDiscoversMetaLessACPChild(t *testing.T) {
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	fixture := buildMetaLessACPChildProject(t)
	web := NewWebServer(fixture.cfg(t))

	response, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
		Key:        fixture.project.ID,
		WorkingDir: fixture.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("project delete with a meta-less ACP child: %v", err)
	}
	if len(response.Skipped) != 0 {
		t.Fatalf("project delete skipped %+v, want the meta-less child removed", response.Skipped)
	}
	requireMetaLessChildReaped(t, fixture)
	if state, ok := web.cfg.DeletionStore.TargetState(localAppRef(fixture.childID), fixture.childID); !ok || state != hubcore.DeletionStateDeleted {
		t.Fatalf("meta-less child target state = %q, %v; want deleted", state, ok)
	}
	if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, fixture.parentID)); !os.IsNotExist(err) {
		t.Fatalf("crashed ACP root metadata survived the delete: %v", err)
	}
}

func TestProjectDeleteRetriesSkippedMetaLessACPChild(t *testing.T) {
	fixture := buildMetaLessACPChildProject(t)
	independent := writeACPRoot(t, fixture.stateDir, fixture.project.CanonicalPath)
	lock := filepath.Join(schema.SessionsDir(fixture.stateDir), "."+fixture.childID+".history-lock")
	if err := os.Mkdir(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	web := NewWebServer(fixture.cfg(t))
	params := appwire.ProjectDeleteParams{Key: fixture.project.ID, WorkingDir: fixture.project.CanonicalPath}
	first, err := dispatchProjectDelete(t, web, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Deleted) != 1 || first.Deleted[0] != independent || len(first.Skipped) != 2 {
		t.Errorf("deleted %v, skipped %v; want only %s deleted", first.Deleted, first.Skipped, independent)
	}
	requireVendorGroupLive(t, fixture.stateDir, fixture.childID, fixture.child)
	if _, err := os.Stat(schema.SessionDelegateJournalPath(fixture.stateDir, fixture.parentID)); err != nil {
		t.Errorf("lost the only record of the skipped child: %v", err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	retry, err := dispatchProjectDelete(t, web, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(retry.Deleted) != 2 || len(retry.Skipped) != 0 {
		t.Fatalf("retry deleted %v, skipped %v, child alive: %t", retry.Deleted, retry.Skipped, fixture.child.alive())
	}
	requireMetaLessChildReaped(t, fixture)
	if _, err := os.Stat(schema.SessionMetaPath(fixture.stateDir, fixture.parentID)); !os.IsNotExist(err) {
		t.Fatalf("crashed ACP root metadata survived the retry: %v", err)
	}
}

// TestSessionDeleteMetaLessACPChild pins the single-session ownership path: a
// pre-spawn-crash child of a crashed ACP root is deletable even though its own
// metadata never existed and an unrelated daemon keeps the roster non-empty.
func TestSessionDeleteMetaLessACPChild(t *testing.T) {
	fixture := buildMetaLessACPChildProject(t)
	web := NewWebServer(fixture.cfg(t))

	response, err := dispatchSessionDelete(t, web, appwire.SessionDeleteParams{Ref: localAppRef(fixture.childID)})
	if err != nil {
		t.Fatalf("delete meta-less ACP child: %v", err)
	}
	if len(response.Skipped) != 0 {
		t.Fatalf("meta-less child delete skipped %+v, want it accepted", response.Skipped)
	}
	requireMetaLessChildReaped(t, fixture)
	if state, ok := web.cfg.DeletionStore.TargetState(localAppRef(fixture.childID), fixture.childID); !ok || state != hubcore.DeletionStateDeleted {
		t.Fatalf("meta-less child target state = %q, %v; want deleted", state, ok)
	}
}

// TestProjectDeleteResumeOwnsMetaLessACPChild pins the resume ownership path
// (acquireProjectDeletionCandidates' shared acquirer): a committed project
// generation naming the meta-less child resumes and completes instead of
// refusing the child for missing ownership metadata.
func TestProjectDeleteResumeOwnsMetaLessACPChild(t *testing.T) {
	fixture := buildMetaLessACPChildProject(t)
	web := NewWebServer(fixture.cfg(t))

	// Build the web server before committing the generation so startup
	// recovery does not resume it; this test drives the delete request's own
	// resume path.
	targets := []hubcore.DeletionTarget{
		{Ref: localAppRef(fixture.parentID), ThreadID: fixture.parentID},
		{Ref: localAppRef(fixture.childID), ThreadID: fixture.childID},
	}
	if _, err := web.cfg.DeletionStore.BeginProject(fixture.project.ID, targets, true); err != nil {
		t.Fatalf("commit the project deletion fence: %v", err)
	}

	response, err := dispatchProjectDelete(t, web, appwire.ProjectDeleteParams{
		Key:        fixture.project.ID,
		WorkingDir: fixture.project.CanonicalPath,
	})
	if err != nil {
		t.Fatalf("resume project delete with a meta-less ACP child: %v", err)
	}
	if len(response.Skipped) != 0 {
		t.Fatalf("resumed project delete skipped %+v, want the meta-less child removed", response.Skipped)
	}
	requireMetaLessChildReaped(t, fixture)
	if state, ok := web.cfg.DeletionStore.TargetState(localAppRef(fixture.childID), fixture.childID); !ok || state != hubcore.DeletionStateDeleted {
		t.Fatalf("meta-less child target state = %q, %v; want deleted", state, ok)
	}
}

// TestProjectSessionOwnershipAcceptsMetaLessACPChild pins the ownership
// boundary both whole-project paths call: a meta-less child whose ACP parent is
// a confirmed-offline crash marker, with an unrelated daemon live on the hub,
// is an unowned target rather than an unreadable one.
func TestProjectSessionOwnershipAcceptsMetaLessACPChild(t *testing.T) {
	fixture := buildMetaLessACPChildProject(t)
	cfg := fixture.cfg(t)
	live, err := projectSessionOwnership(t.Context(), cfg, fixture.childID)
	if err != nil {
		t.Fatalf("ownership of a meta-less ACP child of a crashed parent = %v, want an unowned target", err)
	}
	if live {
		t.Fatal("a meta-less ACP child of a crashed parent read as live")
	}
}
