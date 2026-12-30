package transcriptsearch

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

func TestFind_ProjectName_LinkedGitWorktree(t *testing.T) {
	t.Parallel()
	main, wt := gittest.NewLinkedWorktree(t)
	dir := transcripttest.NewBucket(t)
	sid := identifier.MustNewSessionID()
	now := time.Now().UTC().Truncate(time.Second)

	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:         sid,
		Name:       "worktree session",
		WorkingDir: wt,
		UpdatedAt:  now,
		TurnCount:  3,
	}, "worktree test")

	deps := findHost{stateDir: dir, sessionID: sid}
	matches := matchesFromEnvelope(t, decodeEnvelope(t, marshalFind(t, deps, Request{})))
	if len(matches) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matches))
	}
	wantProject := filepath.Base(main)
	if got := matches[0]["project"]; got != wantProject {
		t.Fatalf("match project = %v, want main repo root basename %q (not worktree leaf %q)", got, wantProject, filepath.Base(wt))
	}
}

func TestFind_ProjectName_QueryModeUsesMainRepoRoot(t *testing.T) {
	t.Parallel()
	main, wt := gittest.NewLinkedWorktree(t)
	dir := transcripttest.NewBucket(t)
	sid := identifier.MustNewSessionID()
	now := time.Now().UTC().Truncate(time.Second)

	transcripttest.SeedSessionSpec(t, dir, transcripttest.SessionSpec{
		ID:         sid,
		Name:       "worktree query session",
		WorkingDir: wt,
		UpdatedAt:  now,
		TurnCount:  3,
	}, "content search needle here")

	deps := findHost{stateDir: dir, sessionID: sid}
	matches := matchesFromEnvelope(t, decodeEnvelope(t, marshalFind(t, deps, Request{Query: "content search needle"})))
	if len(matches) != 1 {
		t.Fatalf("expected 1 match, got %d", len(matches))
	}
	wantProject := filepath.Base(main)
	if got := matches[0]["project"]; got != wantProject {
		t.Fatalf("query-mode project = %v, want main repo root basename %q (not worktree leaf %q)", got, wantProject, filepath.Base(wt))
	}
}

func TestFind_ProjectName_FallbacksAndOrdinaryDirectories(t *testing.T) {
	// Serial: the configured-bucket fixtures below pin XDG_STATE_HOME, and
	// t.Setenv cannot run under t.Parallel.

	// 1. Hyphenated repo name in an in-repo worktree must not be truncated to the last hyphen
	m1 := schema.SessionMeta{}
	m1.EnvInfo.WorkingDir = "/home/jesse/git/my-cool-repo/.claude/worktrees/fix-foo"
	if got := projectName(m1); got != "my-cool-repo" {
		t.Fatalf("projectName(.claude/worktrees) = %q, want %q", got, "my-cool-repo")
	}

	m2 := schema.SessionMeta{}
	m2.EnvInfo.WorkingDir = "/home/jesse/git/my-cool-repo/.worktrees/fix-foo"
	if got := projectName(m2); got != "my-cool-repo" {
		t.Fatalf("projectName(.worktrees) = %q, want %q", got, "my-cool-repo")
	}

	m2b := schema.SessionMeta{}
	m2b.EnvInfo.WorkingDir = "/home/jesse/git/my-cool-repo/.evener/worktrees/fix-foo"
	if got := projectName(m2b); got != "my-cool-repo" {
		t.Fatalf("projectName(.evener/worktrees) = %q, want %q", got, "my-cool-repo")
	}

	m3 := schema.SessionMeta{}
	m3.EnvInfo.WorkingDir = "/home/jesse/git/my-cool-repo/.git/worktrees/fix-foo"
	if got := projectName(m3); got != "my-cool-repo" {
		t.Fatalf("projectName(.git/worktrees) = %q, want %q", got, "my-cool-repo")
	}

	// 2. Ordinary non-git directory must not be altered or lossily split
	mNotes := schema.SessionMeta{}
	mNotes.EnvInfo.WorkingDir = "/home/jesse/my-notes"
	if got := projectName(mNotes); got != "my-notes" {
		t.Fatalf("projectName(ordinary dir) = %q, want %q", got, "my-notes")
	}

	// 3. WorktreeRestoreRoot / HomeDir takes precedence when in a worktree
	mRestore := schema.SessionMeta{
		WorktreePath:        "/home/jesse/evener/.worktrees/branch",
		WorktreeRestoreRoot: "/home/jesse/evener",
	}
	mRestore.EnvInfo.WorkingDir = "/home/jesse/evener/.worktrees/branch"
	if got := projectName(mRestore); got != "evener" {
		t.Fatalf("projectName(WorktreeRestoreRoot) = %q, want %q", got, "evener")
	}

	// 4. Deleted delegate worktree in Evener state dir falls back to root session meta in bucketDir
	bucketDir := t.TempDir()
	rootSID := identifier.MustNewSessionID()
	rootMeta := schema.SessionMeta{
		ID:                  rootSID,
		WorktreeRestoreRoot: "/home/jesse/my-cool-project",
	}
	rootMeta.EnvInfo.WorkingDir = "/home/jesse/my-cool-project"
	if err := schema.SaveSessionMeta(bucketDir, rootMeta); err != nil {
		t.Fatal(err)
	}

	childMeta := schema.SessionMeta{
		ID: identifier.MustNewSessionID(),
	}
	childMeta.EnvInfo.WorkingDir = filepath.Join(bucketDir, "sessions", rootSID, "worktrees", "dlg_123")
	if got := projectName(childMeta, bucketDir); got != "my-cool-project" {
		t.Fatalf("projectName(state-dir delegate worktree) = %q, want %q", got, "my-cool-project")
	}

	// 5. Unresolvable Evener state-dir worktree: see
	// TestFind_ProjectName_StateWorktreeWithoutBucketMetadata, which pins
	// XDG_STATE_HOME because the case turns on the configured state root.

	// 6. Two-pass bucket scan: GitOriginURL on sibling session takes precedence over older non-worktree home.
	// The bucket must be a real project bucket: sibling inference is scoped to those (see 10).
	twoPassDir := transcripttest.NewConfiguredBucket(t)
	s1 := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	s1.EnvInfo.WorkingDir = "/tmp/some-plain-dir"
	if err := schema.SaveSessionMeta(twoPassDir, s1); err != nil {
		t.Fatal(err)
	}
	s2 := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	s2.EnvInfo.GitOriginURL = "git@github.com:owner/authoritative-repo.git"
	if err := schema.SaveSessionMeta(twoPassDir, s2); err != nil {
		t.Fatal(err)
	}
	mTestTwoPass := schema.SessionMeta{}
	mTestTwoPass.EnvInfo.WorkingDir = filepath.Join(twoPassDir, "worktrees", "some-bucket", "lane")
	if got := projectName(mTestTwoPass, twoPassDir); got != "authoritative-repo" {
		t.Fatalf("projectName(two-pass bucket scan) = %q, want %q", got, "authoritative-repo")
	}

	// 7. An ordinary non-Git directory that merely has a "worktrees" segment must
	// keep its own basename, not be classified as a deleted Evener state worktree.
	mOrdinaryWorktrees := schema.SessionMeta{}
	mOrdinaryWorktrees.EnvInfo.WorkingDir = "/tmp/worktrees/notes"
	if got := projectName(mOrdinaryWorktrees, transcripttest.NewBucket(t)); got != "notes" {
		t.Fatalf("projectName(/tmp/worktrees/notes) = %q, want %q", got, "notes")
	}

	// 8. A deleted delegate worktree whose WorktreeRestoreRoot is a subdirectory of
	// the repository resolves the main root, so the project is the repo's name and
	// not the subdirectory's.
	restoreMain, _ := gittest.NewLinkedWorktree(t)
	restoreSub := filepath.Join(restoreMain, "pkg")
	if err := os.MkdirAll(restoreSub, 0o755); err != nil {
		t.Fatal(err)
	}
	restoreSID := identifier.MustNewSessionID()
	restoreMeta := schema.SessionMeta{ID: restoreSID, WorktreeRestoreRoot: restoreSub}
	restoreMeta.EnvInfo.WorkingDir = restoreSub
	restoreBucket := transcripttest.NewConfiguredBucket(t)
	if err := schema.SaveSessionMeta(restoreBucket, restoreMeta); err != nil {
		t.Fatal(err)
	}
	restoreWD := schema.SessionMeta{}
	restoreWD.EnvInfo.WorkingDir = filepath.Join(restoreBucket, "sessions", restoreSID, "worktrees", "dlg_restore_sub")
	if got, want := projectName(restoreWD, restoreBucket), filepath.Base(restoreMain); got != want {
		t.Fatalf("projectName(delegate restore root in repo subdirectory) = %q, want repo root %q", got, want)
	}

	// 8b. A restore root that is itself a linked worktree resolves to the shared
	// main checkout from the .git pointer alone. This is the layout a process
	// would have needed Git for; the label must answer without running one.
	linkedMain, linkedWT := gittest.NewLinkedWorktree(t)
	if err := os.MkdirAll(filepath.Join(linkedWT, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkedSID := identifier.MustNewSessionID()
	linkedMeta := schema.SessionMeta{ID: linkedSID, WorktreeRestoreRoot: linkedWT}
	linkedMeta.EnvInfo.WorkingDir = filepath.Join(linkedWT, "pkg")
	linkedBucket := transcripttest.NewConfiguredBucket(t)
	if err := schema.SaveSessionMeta(linkedBucket, linkedMeta); err != nil {
		t.Fatal(err)
	}
	linkedWD := schema.SessionMeta{}
	linkedWD.EnvInfo.WorkingDir = filepath.Join(linkedBucket, "sessions", linkedSID, "worktrees", "dlg_linked")
	if got, want := projectName(linkedWD, linkedBucket), filepath.Base(linkedMain); got != want {
		t.Fatalf("projectName(delegate restore root in a linked worktree) = %q, want main checkout %q", got, want)
	}

	// 9. Same resolution for the bucket-wide pass that reads a sibling's
	// WorktreeRestoreRoot when the worktree's own session has no meta.
	restoreSiblingBucket := transcripttest.NewConfiguredBucket(t)
	siblingRestore := schema.SessionMeta{ID: identifier.MustNewSessionID(), WorktreeRestoreRoot: restoreSub}
	if err := schema.SaveSessionMeta(restoreSiblingBucket, siblingRestore); err != nil {
		t.Fatal(err)
	}
	siblingWD := schema.SessionMeta{}
	siblingWD.EnvInfo.WorkingDir = filepath.Join(restoreSiblingBucket, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_sibling_sub")
	if got, want := projectName(siblingWD, restoreSiblingBucket), filepath.Base(restoreMain); got != want {
		t.Fatalf("projectName(bucket-wide sibling restore root in repo subdirectory) = %q, want repo root %q", got, want)
	}

	// 10. A flat --state-dir holds sessions from several repositories, so an
	// originless delegate worktree must not borrow a sibling's project.
	flatDir := filepath.Join(t.TempDir(), "flat-state-dir")
	if err := os.MkdirAll(flatDir, 0o755); err != nil {
		t.Fatal(err)
	}
	flatSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	flatSibling.EnvInfo.GitOriginURL = "git@github.com:owner/other-repo.git"
	if err := schema.SaveSessionMeta(flatDir, flatSibling); err != nil {
		t.Fatal(err)
	}
	mFlat := schema.SessionMeta{}
	mFlat.EnvInfo.WorkingDir = filepath.Join(flatDir, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_flat")
	if got := projectName(mFlat, flatDir); got != "" {
		t.Fatalf("projectName(flat state-dir delegate worktree) = %q, want empty (no cross-repo sibling inference)", got)
	}

	// 11. A flat --state-dir's own managed worktree lives at
	// <stateDir>/worktrees/<projectID>/<lane>. It is still a state worktree, so it
	// must not fall through to the lane leaf as a phantom project name.
	mFlatManaged := schema.SessionMeta{}
	mFlatManaged.EnvInfo.WorkingDir = filepath.Join(flatDir, "worktrees", "a-project-0123456789", "dlg_lane")
	if got := projectName(mFlatManaged, flatDir); got != "" {
		t.Fatalf("projectName(flat state-dir managed worktree) = %q, want empty (not the lane leaf)", got)
	}

	// 12. The resolver is shared across result rows (find sorts newest first), so
	// one worktree's answer must not stand in for another's. A newer deleted
	// worktree with no recoverable project must not suppress the project of the
	// older worktree whose own session metadata names one, and the older one's
	// project must not be inherited by the next originless worktree.
	sharedDir := filepath.Join(t.TempDir(), "shared-flat-dir")
	if err := os.MkdirAll(sharedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	r := newProjectNameResolver()
	ownerSID, bareSID := identifier.MustNewSessionID(), identifier.MustNewSessionID()
	otherBareSID := identifier.MustNewSessionID()
	ownerMeta := schema.SessionMeta{ID: ownerSID}
	ownerMeta.EnvInfo.GitOriginURL = "git@github.com:owner/owner-repo.git"
	if err := schema.SaveSessionMeta(sharedDir, ownerMeta); err != nil {
		t.Fatal(err)
	}
	sharedWD := func(sid, lane string) schema.SessionMeta {
		m := schema.SessionMeta{}
		m.EnvInfo.WorkingDir = filepath.Join(sharedDir, "sessions", sid, "worktrees", lane)
		return m
	}
	if got := r.projectName(sharedWD(bareSID, "dlg_bare"), sharedDir); got != "" {
		t.Fatalf("projectName(newer originless flat worktree) = %q, want empty", got)
	}
	if got := r.projectName(sharedWD(ownerSID, "dlg_owner"), sharedDir); got != "owner-repo" {
		t.Fatalf("projectName(older flat worktree whose owner names a project) = %q, want %q after an originless worktree resolved", got, "owner-repo")
	}
	if got := r.projectName(sharedWD(otherBareSID, "dlg_other_bare"), sharedDir); got != "" {
		t.Fatalf("projectName(originless flat worktree after an owner-resolved one) = %q, want empty (not the previous owner's project)", got)
	}

	// 12b. In a project bucket sibling inference does cache a name, so the same
	// ordering rule must hold there: a worktree whose own owner names a project
	// reports that project, never the cached sibling name.
	orderBucket := transcripttest.NewConfiguredBucket(t)
	orderSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	orderSibling.EnvInfo.GitOriginURL = "git@github.com:owner/sibling-repo.git"
	if err := schema.SaveSessionMeta(orderBucket, orderSibling); err != nil {
		t.Fatal(err)
	}
	orderOwnerSID := identifier.MustNewSessionID()
	orderOwner := schema.SessionMeta{ID: orderOwnerSID}
	orderOwner.EnvInfo.GitOriginURL = "git@github.com:owner/its-own-repo.git"
	if err := schema.SaveSessionMeta(orderBucket, orderOwner); err != nil {
		t.Fatal(err)
	}
	orderWD := func(sid, lane string) schema.SessionMeta {
		m := schema.SessionMeta{}
		m.EnvInfo.WorkingDir = filepath.Join(orderBucket, "sessions", sid, "worktrees", lane)
		return m
	}
	if got := r.projectName(orderWD(identifier.MustNewSessionID(), "dlg_no_meta"), orderBucket); got != "sibling-repo" {
		t.Fatalf("projectName(worktree with no owner metadata) = %q, want bucket sibling %q", got, "sibling-repo")
	}
	if got := r.projectName(orderWD(orderOwnerSID, "dlg_its_own"), orderBucket); got != "its-own-repo" {
		t.Fatalf("projectName(worktree whose owner names a project) = %q, want %q, not the cached sibling name", got, "its-own-repo")
	}

	// 13. A flat --state-dir whose basename passes identifier.ValidateProjectID
	// (a ten-character numeric suffix) is still not a project bucket: it holds
	// several repositories, so an originless worktree there must not inherit a
	// sibling's project.
	lookalikeDir := filepath.Join(t.TempDir(), "evener-cache-2026111800")
	if err := identifier.ValidateProjectID(filepath.Base(lookalikeDir)); err != nil {
		t.Fatalf("fixture basename %q must pass ValidateProjectID: %v", filepath.Base(lookalikeDir), err)
	}
	if err := os.MkdirAll(lookalikeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lookalikeSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	lookalikeSibling.EnvInfo.GitOriginURL = "git@github.com:owner/unrelated-repo.git"
	if err := schema.SaveSessionMeta(lookalikeDir, lookalikeSibling); err != nil {
		t.Fatal(err)
	}
	mLookalike := schema.SessionMeta{}
	mLookalike.EnvInfo.WorkingDir = filepath.Join(lookalikeDir, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_lookalike")
	if got := projectName(mLookalike, lookalikeDir); got != "" {
		t.Fatalf("projectName(originless worktree in lookalike flat state dir) = %q, want empty", got)
	}

	// 14. A recognized project bucket keeps the sibling fallback even when its
	// name fails identifier.ValidateProjectID: transcript search still enumerates
	// legacy-named buckets, so their sessions must still get a project label.
	transcripttest.PinStateHome(t)
	legacyRoot, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	legacyDir := filepath.Join(legacyRoot, "projects", "0123456789abcdef")
	if err := os.MkdirAll(filepath.Join(legacyDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := identifier.ValidateProjectID(filepath.Base(legacyDir)); err == nil {
		t.Fatalf("fixture bucket name %q must fail ValidateProjectID", filepath.Base(legacyDir))
	}
	legacySibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	legacySibling.EnvInfo.GitOriginURL = "git@github.com:owner/legacy-repo.git"
	if err := schema.SaveSessionMeta(legacyDir, legacySibling); err != nil {
		t.Fatal(err)
	}
	mLegacy := schema.SessionMeta{}
	mLegacy.EnvInfo.WorkingDir = filepath.Join(legacyDir, "worktrees", "dlg_legacy")
	if got := projectName(mLegacy, legacyDir); got != "legacy-repo" {
		t.Fatalf("projectName(legacy-named project bucket worktree) = %q, want %q", got, "legacy-repo")
	}

	// 15. An ordinary non-Git directory that spells a state-shaped path must keep
	// its own basename: the predicate anchors on a recognized state root, not on
	// the segment names.
	mProjectsDemo := schema.SessionMeta{}
	mProjectsDemo.EnvInfo.WorkingDir = "/home/user/projects/demo/worktrees/notes"
	if got := projectName(mProjectsDemo, transcripttest.NewBucket(t)); got != "notes" {
		t.Fatalf("projectName(/home/user/projects/demo/worktrees/notes) = %q, want %q", got, "notes")
	}

	// 16. A managed delegate worktree under a flat --state-dir is written at
	// <stateDir>/worktrees/<projectID>/<lane> and records no owner session, so
	// bucket-wide inference is unavailable. Its recorded parent lives in the same
	// bucket, and the parent's canonical project matches the path's project
	// segment, so the parent names the project.
	managedRepo, _ := gittest.NewLinkedWorktree(t)
	managedProjectID := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(managedRepo)).ID
	managedDir := filepath.Join(t.TempDir(), "managed-flat-dir")
	managedParentID := identifier.MustNewSessionID()
	managedParent := schema.SessionMeta{ID: managedParentID, WorktreeRestoreRoot: managedRepo}
	managedParent.EnvInfo.WorkingDir = managedRepo
	if err := schema.SaveSessionMeta(managedDir, managedParent); err != nil {
		t.Fatal(err)
	}
	mManaged := schema.SessionMeta{ParentSessionID: managedParentID}
	mManaged.EnvInfo.WorkingDir = filepath.Join(managedDir, "worktrees", managedProjectID, "dlg_managed")
	if got, want := projectName(mManaged, managedDir), filepath.Base(managedRepo); got != want {
		t.Fatalf("projectName(managed delegate worktree in flat state dir) = %q, want parent's project %q", got, want)
	}

	// 16b. The parent's project must match the path's project segment: a
	// different repository's parent says nothing about this worktree.
	otherRepo, _ := gittest.NewLinkedWorktree(t)
	otherParentID := identifier.MustNewSessionID()
	otherParent := schema.SessionMeta{ID: otherParentID, WorktreeRestoreRoot: otherRepo}
	otherParent.EnvInfo.WorkingDir = otherRepo
	if err := schema.SaveSessionMeta(managedDir, otherParent); err != nil {
		t.Fatal(err)
	}
	mManagedOther := schema.SessionMeta{ParentSessionID: otherParentID}
	mManagedOther.EnvInfo.WorkingDir = filepath.Join(managedDir, "worktrees", managedProjectID, "dlg_managed_other")
	if got := projectName(mManagedOther, managedDir); got != "" {
		t.Fatalf("projectName(managed worktree whose parent names another project) = %q, want empty (the parent does not own this project)", got)
	}

	// 17. A shared --state-dir override whose path spells the state layout
	// (…/evener/projects/shared) is still not a project bucket: it lies under an
	// archive root, not under the configured state home, so an originless
	// worktree there must not inherit a sibling's label.
	sharedOverride := filepath.Join(t.TempDir(), "srv", "archive", "evener", "projects", "shared")
	if err := os.MkdirAll(filepath.Join(sharedOverride, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	sharedSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sharedSibling.EnvInfo.GitOriginURL = "git@github.com:owner/unrelated-archive-repo.git"
	if err := schema.SaveSessionMeta(sharedOverride, sharedSibling); err != nil {
		t.Fatal(err)
	}
	mSharedOverride := schema.SessionMeta{}
	mSharedOverride.EnvInfo.WorkingDir = filepath.Join(sharedOverride, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_shared")
	if got := projectName(mSharedOverride, sharedOverride); got != "" {
		t.Fatalf("projectName(originless worktree in a shared override spelling the layout) = %q, want empty (not a project bucket under the configured root)", got)
	}
}

// TestFind_ProjectName_StateWorktreeWithoutBucketMetadata covers a deleted state
// worktree whose bucket holds no metadata: the label is empty, never the lane
// leaf, and never read from another bucket the recorded path points into. It is
// not parallel because it pins XDG_STATE_HOME: the case turns on which state root
// the process is configured with, and inheriting the developer's own value would
// let the test read real metadata out of a real some-bucket directory.
func TestFind_ProjectName_StateWorktreeWithoutBucketMetadata(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	stateRoot := filepath.Join(stateHome, "evener")

	// The bucket this row was discovered in: a validated project bucket with no
	// metadata of its own.
	bucket := filepath.Join(stateRoot, "projects", "some-bucket")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	mDeleted := schema.SessionMeta{}
	mDeleted.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", "some-bucket", "revert-rail-slice")
	if got := projectName(mDeleted, bucket); got != "" {
		t.Fatalf("projectName(deleted worktree without bucket metadata) = %q, want empty", got)
	}

	// Bucket A holds a session of its own repository. Sibling inference is
	// bucket-wide, so it must answer only for worktrees recorded inside A: a row
	// in A whose recorded path points into bucket B belongs to B's repository and
	// must not be labelled with A's.
	bucketA := filepath.Join(stateRoot, "projects", "bucket-a")
	bucketB := filepath.Join(stateRoot, "projects", "bucket-b")
	for _, dir := range []string{bucketA, bucketB} {
		if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bucketASibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	bucketASibling.EnvInfo.GitOriginURL = "git@github.com:owner/bucket-a-repo.git"
	if err := schema.SaveSessionMeta(bucketA, bucketASibling); err != nil {
		t.Fatal(err)
	}
	mOtherBucketRow := schema.SessionMeta{}
	mOtherBucketRow.EnvInfo.WorkingDir = filepath.Join(bucketB, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_other_bucket")
	if got := projectName(mOtherBucketRow, bucketA); got != "" {
		t.Fatalf("projectName(row in bucket A recording a worktree in bucket B) = %q, want empty (A's sibling must not name B's worktree)", got)
	}

	// Another bucket under the same state root, reached by a symlink to a
	// workspace that does hold a meta naming a project. The recorded path points
	// into it, but the row's validated bucket is the one above, so neither the
	// owner read nor the sibling scan may follow the link.
	workspace := t.TempDir()
	otherSID := identifier.MustNewSessionID()
	workspaceMeta := schema.SessionMeta{ID: otherSID}
	workspaceMeta.EnvInfo.GitOriginURL = "git@github.com:workspace/linked-repo.git"
	if err := schema.SaveSessionMeta(workspace, workspaceMeta); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(stateRoot, "projects", "other-bucket")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(workspace, other); err != nil {
		t.Fatalf("symlink bucket: %v", err)
	}
	mCross := schema.SessionMeta{}
	mCross.EnvInfo.WorkingDir = filepath.Join(other, "sessions", otherSID, "worktrees", "dlg_cross")
	if got := projectName(mCross, bucket); got != "" {
		t.Fatalf("projectName(recorded path into a symlinked bucket) = %q, want empty (only the validated bucket may be read)", got)
	}
}

// TestFind_ProjectName_ForeignManagedProjectNeedsMatchingEvidence covers a
// --state-dir aimed at another repository's bucket. A managed worktree records
// its project in its path, so when that ID differs from the validated bucket's
// own ID the worktree belongs to a different repository than every session in
// the bucket. The sibling scan must not answer for it: with no evidence about
// this project, the label is omitted.
func TestFind_ProjectName_ForeignManagedProjectNeedsMatchingEvidence(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	// Bucket A is a real project bucket under the configured root, and it holds
	// a session of A's repository — the label the sibling scan would otherwise
	// hand to any managed worktree whose owner is gone.
	bucketA := filepath.Join(stateHome, "evener", "projects", "repo-a-0123456789")
	if err := os.MkdirAll(filepath.Join(bucketA, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket A: %v", err)
	}
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/repo-a.git"
	if err := schema.SaveSessionMeta(bucketA, sibling); err != nil {
		t.Fatal(err)
	}

	// The managed worktree's path carries repo B's project ID, and both lanes of
	// its originless delegate are gone, so neither the owner nor the parent
	// lookup can name it. Only the path's project segment says which repository.
	repoB, _ := gittest.NewLinkedWorktree(t)
	repoBID := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoB)).ID
	if repoBID == identifier.ProjectFromCanonicalPath(identifier.ResolveClean(bucketA)).ID {
		t.Fatalf("fixture error: repo B and bucket A share project ID %q", repoBID)
	}
	mForeign := schema.SessionMeta{ParentSessionID: identifier.MustNewSessionID()}
	mForeign.EnvInfo.WorkingDir = filepath.Join(bucketA, "worktrees", repoBID, "dlg_foreign")
	if got := projectName(mForeign, bucketA); got != "" {
		t.Fatalf("projectName(managed worktree of repo B in repo A's bucket) = %q, want empty (no evidence names repo B)", got)
	}

	// A sibling that does carry repo B's canonical path is evidence, and then the
	// label is allowed: the gate requires evidence, it does not forbid the answer.
	repoBSession := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	repoBSession.EnvInfo.WorkingDir = repoB
	if err := schema.SaveSessionMeta(bucketA, repoBSession); err != nil {
		t.Fatal(err)
	}
	if got, want := projectName(mForeign, bucketA), filepath.Base(repoB); got != want {
		t.Fatalf("projectName(managed worktree once a sibling records its project) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_SymlinkedStateHomeKeepsSiblingInference covers the state
// home itself being a symlink. Startup records buckets under the physical path
// while this process's configuration keeps the link's spelling, so a bucket
// reached through the link must still be recognized as a project bucket and a
// deleted originless worktree must still take its sibling's origin.
func TestFind_ProjectName_SymlinkedStateHomeKeepsSiblingInference(t *testing.T) {
	physical := t.TempDir()
	linkParent := t.TempDir()
	linkedHome := filepath.Join(linkParent, "state-home-link")
	if err := os.Symlink(physical, linkedHome); err != nil {
		t.Fatalf("symlink state home: %v", err)
	}
	t.Setenv("XDG_STATE_HOME", linkedHome)

	// The bucket is created through the phys path, as startup would record it.
	bucket := filepath.Join(physical, "evener", "projects", "linked-home-bucket")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/linked-home-repo.git"
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// The stored bucket path is physical while the configured spelling is the
	// link, so the two differ as strings and must still name the same home.
	m := schema.SessionMeta{}
	m.EnvInfo.WorkingDir = filepath.Join(bucket, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_linked_home")
	if got := projectName(m, bucket); got != "linked-home-repo" {
		t.Fatalf("projectName(originless worktree in a bucket under a symlinked state home) = %q, want the sibling's %q", got, "linked-home-repo")
	}
}

// TestFind_ProjectName_RelativeWorktreeMarkerIsNoLabel covers a legacy record
// whose working directory spells an in-repo worktree path RELATIVELY. The marker
// branches match the path's spelling, so `old-repo/.worktrees/lane` yielded
// `old-repo` even though no directory of that name is known to this process: a
// relative path names no checkout, so its segments are not evidence about a
// repository.
func TestFind_ProjectName_RelativeWorktreeMarkerIsNoLabel(t *testing.T) {
	bucket := t.TempDir()
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	row := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	row.EnvInfo.WorkingDir = filepath.Join("old-repo", ".worktrees", "lane")
	if got := projectName(row, bucket); got != "" {
		t.Fatalf("projectName(row recording the relative worktree path %q) = %q, want no label: a relative record names no checkout", row.EnvInfo.WorkingDir, got)
	}
}

// newNamedCheckout builds an origin-less repository whose directory name is
// distinct, so a label that names the wrong checkout is visible in the result.
func newNamedCheckout(t *testing.T, name string) string {
	t.Helper()
	base := t.TempDir()
	gittest.Run(t, base, "init", "-q", name)
	dir := filepath.Join(base, name)
	gittest.Run(t, dir, "commit", "-q", "--allow-empty", "-m", "init")
	return dir
}

// TestFind_ProjectName_SameProjectManagedLaneKeepsSiblingOrigin covers a bucket
// written by the runtime layout helper: <stateRoot>/projects/<projectID>. The
// bucket's own project ID is its basename, so a managed lane whose path segment
// carries that same ID belongs to the bucket's repository. Reading the ID from
// a hash of the bucket's path instead answers with a different ID for the same
// repository, which makes the lane read as foreign: its sibling is then skipped
// for want of matching evidence even when that sibling's only surviving record
// is a Git origin, and the bucket cache is bypassed for every such row.
func TestFind_ProjectName_SameProjectManagedLaneKeepsSiblingOrigin(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	checkout := newNamedCheckout(t, "same-project-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(checkout))
	if project.ID == "" || identifier.ValidateProjectID(project.ID) != nil {
		t.Fatalf("fixture project ID %q is not a valid bucket basename", project.ID)
	}
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if want := project.ID; filepath.Base(bucket) != want {
		t.Fatalf("runtime layout helper wrote bucket %q, want basename %q", bucket, want)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The sibling survives only as metadata: its checkout is gone, so the only
	// thing it can still say about this project is the origin it recorded.
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/same-project-repo.git"
	sibling.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "deleted-checkout")
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// The managed lane records the project in its own path and no owner session,
	// so the sibling scan is what can name it.
	//
	// The resolver is shared across result rows (find sorts newest first), which
	// is the only way the bucket cache is observable: the package-level
	// projectName builds a fresh one per call.
	r := newProjectNameResolver()
	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, "dlg_same_project")
	const want = "same-project-repo"
	got := r.projectName(lane, bucket)
	if got != want {
		t.Fatalf("projectName(managed lane in its own project bucket) = %q, want the sibling's %q (the bucket basename is its project ID)", got, want)
	}

	// The next row in the same bucket gets the same answer. The resolver is
	// shared across result rows (find sorts newest first), so this pins that one
	// row's answer does not depend on which rows preceded it. It does NOT pin a
	// cache: the sibling-label cache was removed because a bucket-wide key could
	// serve one row's row-specific answer to another row, which was worse than the
	// reread it saved.
	nextLane := schema.SessionMeta{}
	nextLane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, "dlg_same_project_next")
	if got := r.projectName(nextLane, bucket); got != want {
		t.Fatalf("projectName(second lane in the same bucket) = %q, want %q from the same sibling evidence", got, want)
	}
}

// TestFind_ProjectName_StateLaneStopsGitWalkAtLaneRoot covers a shared --state-dir
// that lives inside checkout A while holding a managed delegate lane for
// checkout B. Deleting the originless lane leaves nothing at the lane path, so a
// Git walk that climbs from it finds A's .git and answers with A — before the
// same-bucket parent lookup, which knows the lane belongs to B, is consulted.
// The lane is identified from the state directory first and the walk stops at
// the lane root; a lane that still exists keeps resolving through its pointer.
func TestFind_ProjectName_StateLaneStopsGitWalkAtLaneRoot(t *testing.T) {
	checkoutA := newNamedCheckout(t, "checkout-a")
	checkoutB := newNamedCheckout(t, "checkout-b")

	// The shared override sits inside A and spells no Evener layout at all: it is
	// recognized as this row's bucket, and nothing else.
	stateDir := filepath.Join(checkoutA, "shared-state")
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	parentID := identifier.MustNewSessionID()
	parent := schema.SessionMeta{ID: parentID, WorktreeRestoreRoot: checkoutB}
	parent.EnvInfo.WorkingDir = checkoutB
	if err := schema.SaveSessionMeta(stateDir, parent); err != nil {
		t.Fatal(err)
	}

	// The delegate's own metadata is gone with its lane; only the parent remains.
	delegateID := identifier.MustNewSessionID()
	lanePath := filepath.Join(stateDir, "sessions", delegateID, "worktrees", "dlg_checkout_b")
	deletedLane := schema.SessionMeta{ParentSessionID: parentID}
	deletedLane.EnvInfo.WorkingDir = lanePath
	const wantB = "checkout-b"
	if got := projectName(deletedLane, stateDir); got != wantB {
		t.Fatalf("projectName(deleted lane for checkout B in a state dir inside checkout A) = %q, want the parent's %q, not the enclosing checkout %q", got, wantB, filepath.Base(checkoutA))
	}

	// The confinement must not break a lane that still exists: its own .git
	// pointer names the main checkout, and that is the label.
	gittest.Run(t, checkoutB, "worktree", "add", "-q", lanePath, "-b", "lane-b")
	liveLane := schema.SessionMeta{ParentSessionID: parentID}
	liveLane.EnvInfo.WorkingDir = lanePath
	if got, gotWant := projectName(liveLane, stateDir), wantB; got != gotWant {
		t.Fatalf("projectName(live lane for checkout B) = %q, want %q", got, gotWant)
	}
}

// TestFind_ProjectName_BucketMatchingLaneExcludesConflictingSibling covers a
// lane whose project segment IS its bucket's ID, so it matches by name. That
// match alone is not evidence of ownership: another repository's session can be
// given this bucket with --state-dir. A sibling that positively resolves to a
// different project is about another repository, so it must be neither selected
// nor cached — caching is what would turn one wrong label into every later
// row's label. A sibling with no project evidence still answers.
func TestFind_ProjectName_BucketMatchingLaneExcludesConflictingSibling(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	checkout := newNamedCheckout(t, "owning-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(checkout))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// Another repository's live checkout, saved into this bucket as a newer
	// session — what --state-dir aimed at the wrong bucket produces.
	intruderRepo := newNamedCheckout(t, "intruder-repo")
	intruder := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	intruder.EnvInfo.GitOriginURL = "git@github.com:other/intruder-repo.git"
	intruder.EnvInfo.WorkingDir = intruderRepo
	if err := schema.SaveSessionMeta(bucket, intruder); err != nil {
		t.Fatal(err)
	}

	r := newProjectNameResolver()
	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, "dlg_bucket_matching")

	// With the only sibling naming another project, the lane has no evidence for
	// its own project and must not take the intruder's.
	if got := r.projectName(lane, bucket); got != "" {
		t.Fatalf("projectName(bucket-matching lane with only a conflicting sibling) = %q, want empty (the sibling names another project)", got)
	}

	// The refusal must not have been cached: a later row must still be able to
	// take a genuine sibling's evidence, and this bucket now gains one. Its
	// recorded checkout is the bucket's own repository, so its project evidence
	// matches the lane's segment.
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/owning-repo.git"
	sibling.EnvInfo.WorkingDir = checkout
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}
	nextLane := schema.SessionMeta{}
	nextLane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, "dlg_bucket_matching_next")
	if got, want := r.projectName(nextLane, bucket), "owning-repo"; got != want {
		t.Fatalf("projectName(next bucket-matching lane once a matching sibling exists) = %q, want %q (the empty answer must not have been cached)", got, want)
	}
}

// TestFind_ProjectName_CrossBucketParentNeedsLaneEvidence covers a row in bucket
// A recording a deleted session-owned lane in bucket B. A session-owned path
// carries no managed project ID, so without evidence the parent lookup would
// accept a parent in A — whose metadata describes A's repository — and return A
// before the cross-bucket guard is reached. The parent must be tied to the lane
// it names: same bucket, a matching managed project ID, or being that lane's own
// recorded owner.
func TestFind_ProjectName_CrossBucketParentNeedsLaneEvidence(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	bucketA := filepath.Join(stateHome, "evener", "projects", "repo-a-0123456789")
	bucketB := filepath.Join(stateHome, "evener", "projects", "repo-b-0123456789")
	for _, dir := range []string{bucketA, bucketB} {
		if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	// The parent lives in A and names A's repository. It is not the lane's owner:
	// the lane's path encodes a different session as its owner.
	parentID := identifier.MustNewSessionID()
	parent := schema.SessionMeta{ID: parentID, WorktreeRestoreRoot: newNamedCheckout(t, "repo-a")}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-a.git"
	if err := schema.SaveSessionMeta(bucketA, parent); err != nil {
		t.Fatal(err)
	}

	ownerInB := identifier.MustNewSessionID()
	row := schema.SessionMeta{ParentSessionID: parentID}
	row.EnvInfo.WorkingDir = filepath.Join(bucketB, "sessions", ownerInB, "worktrees", "dlg_in_b")
	if got := projectName(row, bucketA); got != "" {
		t.Fatalf("projectName(row in A recording a deleted lane in B with a parent in A) = %q, want empty (that parent is not evidence about B's lane)", got)
	}

	// Same-bucket parent recovery is preserved: a parent in the row's own bucket
	// does name the lane's project.
	sameParentID := identifier.MustNewSessionID()
	sameParent := schema.SessionMeta{ID: sameParentID, WorktreeRestoreRoot: newNamedCheckout(t, "repo-a")}
	sameParent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-a.git"
	if err := schema.SaveSessionMeta(bucketA, sameParent); err != nil {
		t.Fatal(err)
	}
	sameBucketRow := schema.SessionMeta{ParentSessionID: sameParentID}
	sameBucketRow.EnvInfo.WorkingDir = filepath.Join(bucketA, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_in_a")
	if got, want := projectName(sameBucketRow, bucketA), "repo-a"; got != want {
		t.Fatalf("projectName(deleted lane in A with a parent in A) = %q, want %q", got, want)
	}

	// The lane's own recorded owner is evidence in any bucket: when the parent is
	// exactly the session the lane's path names, it does describe this lane.
	ownerParent := schema.SessionMeta{ID: ownerInB, WorktreeRestoreRoot: newNamedCheckout(t, "repo-b")}
	ownerParent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	if err := schema.SaveSessionMeta(bucketA, ownerParent); err != nil {
		t.Fatal(err)
	}
	ownerRow := schema.SessionMeta{ParentSessionID: ownerInB}
	ownerRow.EnvInfo.WorkingDir = filepath.Join(bucketB, "sessions", ownerInB, "worktrees", "dlg_in_b_owned")
	if got, want := projectName(ownerRow, bucketA), "repo-b"; got != want {
		t.Fatalf("projectName(deleted lane whose recorded owner is its parent) = %q, want %q", got, want)
	}
}

// discoverySnapshot is the bucket metadata snapshot discovery hands a resolver,
// which is what activates the sibling evidence cache. Without it the resolver
// reads live on every row, so a test about cached evidence would exercise only
// the uncached path.
func discoverySnapshot(t *testing.T, bucket string) map[string][]schema.SessionMeta {
	t.Helper()
	metas, err := schema.ListSessionMetas(bucket)
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]schema.SessionMeta{bucket: metas}
}

// TestFind_ProjectName_CacheKeyedByEligibility covers the cache key. The
// resolver is shared across result rows, and one bucket can answer differently
// depending on the row: a session-owned lane with no project segment accepts any
// sibling, while a managed lane whose path names a project excludes siblings
// that identify a different one. Caching under the bucket alone lets the first
// row's answer be served to the second, so the same managed lane gets a
// different label depending on which rows came before it — and the wrong one.
func TestFind_ProjectName_CacheKeyedByEligibility(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	// Bucket A, from the runtime layout helper, holding one sibling from another
	// repository: the only thing the bucket can say about a lane is B's project.
	repoA := newNamedCheckout(t, "repo-a")
	projectA := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoA))
	bucket, err := bucketDirForProject(stateHome, projectA)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	repoB := newNamedCheckout(t, "repo-b")
	other := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	other.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	other.EnvInfo.WorkingDir = repoB
	if err := schema.SaveSessionMeta(bucket, other); err != nil {
		t.Fatal(err)
	}
	// The snapshot is what puts the cache key this test covers under test.
	snapshot := discoverySnapshot(t, bucket)

	// The managed lane names repo A, so only evidence about A may answer for it,
	// and there is none. Alone it must be labelled empty.
	managedLane := schema.SessionMeta{}
	managedLane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectA.ID, "dlg_managed")

	// A session-owned lane in the same bucket has no project segment, so it
	// accepts the sibling and reports repo B.
	sessionLane := schema.SessionMeta{}
	sessionLane.EnvInfo.WorkingDir = filepath.Join(bucket, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_session")

	if got, want := newProjectNameResolver(snapshot).projectName(managedLane, bucket), ""; got != want {
		t.Fatalf("projectName(managed lane for repo A, alone) = %q, want empty", got)
	}

	// Now the ordering that used to leak: the permissive row answers first and
	// caches repo B under the bucket. The managed lane must not read that.
	r := newProjectNameResolver(snapshot)
	if got, want := r.projectName(sessionLane, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(session-owned lane, no project segment) = %q, want the sibling's %q", got, want)
	}
	if got := r.projectName(managedLane, bucket); got != "" {
		t.Fatalf("projectName(managed lane for repo A after a session-owned row) = %q, want empty (it must get the same answer it gets alone)", got)
	}

	// The reverse order must also hold: a managed lane's answer is not served to
	// the permissive row.
	r2 := newProjectNameResolver(snapshot)
	if got := r2.projectName(managedLane, bucket); got != "" {
		t.Fatalf("projectName(managed lane first) = %q, want empty", got)
	}
	if got, want := r2.projectName(sessionLane, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(session-owned lane after a managed row) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_OrdinaryDirectoryIsItsOwnProject covers an ordinary
// non-Git directory used as a sibling. It has no .git, so a check that treats
// "no Git root" as unknown lets its basename stand in for a managed lane's
// project — exactly what a session launched from such a directory with
// --state-dir aimed at another repository's bucket would supply. The directory
// does have a canonical project of its own, and it is not the lane's.
func TestFind_ProjectName_OrdinaryDirectoryIsItsOwnProject(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	repoA := newNamedCheckout(t, "repo-a")
	projectA := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoA))
	bucket, err := bucketDirForProject(stateHome, projectA)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// A plain directory, no .git, named so its basename is unmistakable.
	plain := filepath.Join(t.TempDir(), "unrelated-scratch-dir")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatalf("mkdir plain: %v", err)
	}
	plainSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	plainSibling.EnvInfo.WorkingDir = plain
	if err := schema.SaveSessionMeta(bucket, plainSibling); err != nil {
		t.Fatal(err)
	}

	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectA.ID, "dlg_plain_sibling")
	if got := projectName(lane, bucket); got != "" {
		t.Fatalf("projectName(managed lane whose only sibling is an unrelated plain directory) = %q, want empty (that directory is its own project)", got)
	}

	// Two ordinary directories that share a basename are still two projects: a
	// project ID names the whole canonical path, not its last segment. Pin that,
	// because the exclusion above rests on it. A lane whose own project segment
	// is one of these directories must not exclude the other, even though both
	// are "notes".
	one := filepath.Join(t.TempDir(), "notes")
	two := filepath.Join(t.TempDir(), "notes")
	for _, dir := range []string{one, two} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	oneProject := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(one))
	twoProject := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(two))
	if oneProject.ID == twoProject.ID {
		t.Fatalf("two directories named %q share project ID %q, so a basename could stand in for a path", filepath.Base(one), oneProject.ID)
	}
	oneBucket, err := bucketDirForProject(stateHome, oneProject)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(oneBucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	sameNameSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sameNameSibling.EnvInfo.WorkingDir = two
	if err := schema.SaveSessionMeta(oneBucket, sameNameSibling); err != nil {
		t.Fatal(err)
	}
	sameNameLane := schema.SessionMeta{}
	sameNameLane.EnvInfo.WorkingDir = filepath.Join(oneBucket, "worktrees", oneProject.ID, "dlg_same_basename")
	// The sibling is a different project despite the shared basename, so it may
	// not name this lane: empty. A comparison on basenames would call them equal
	// and answer "notes" from a directory the lane does not belong to.
	if got := projectName(sameNameLane, oneBucket); got != "" {
		t.Fatalf("projectName(lane for %s with a sibling directory %s) = %q, want empty (same basename, different project)", one, two, got)
	}
}

// TestFind_ProjectName_SiblingOriginSurvivesDeletedLaneInsideCheckout covers the
// state home living inside checkout A while a sibling belongs to repo B. When
// the sibling's own lane is deleted, an unbounded walk from its recorded path
// finds A's .git and rejects the sibling as conflicting evidence, so the label
// is omitted — even though its saved origin is the only surviving evidence, and
// it agrees with the row being labelled. The lane boundary applies to sibling
// metadata too.
func TestFind_ProjectName_SiblingOriginSurvivesDeletedLaneInsideCheckout(t *testing.T) {
	checkoutA := newNamedCheckout(t, "checkout-a")
	stateHome := filepath.Join(checkoutA, "nested-state")
	t.Setenv("XDG_STATE_HOME", stateHome)

	// A project bucket under the configured root, which is now inside checkout A.
	repoB := newNamedCheckout(t, "repo-b")
	projectB := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoB))
	bucket := filepath.Join(stateHome, "evener", "projects", projectB.ID)
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The sibling's lane is a state-managed one whose checkout is gone: only its
	// metadata and its saved origin remain.
	siblingLane := filepath.Join(bucket, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_gone")
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	sibling.EnvInfo.WorkingDir = siblingLane
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// The row is a managed lane for the same repository B, so the sibling's
	// origin is evidence that names the row's own project.
	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectB.ID, "dlg_own")
	if got, want := projectName(row, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(managed lane with a deleted-lane sibling inside checkout A) = %q, want the sibling's saved origin %q", got, want)
	}
}

// TestFind_ProjectName_DeletedLaneRecordsItsProject covers a sibling whose
// managed lane has been deleted. Deleting a worktree deletes the checkout, not
// the project the lane belonged to: <stateDir>/worktrees/<projectID>/<lane>
// still records it. A check that reads only the surviving checkout drops that
// record, so a lane from repository B, sitting in repository A's bucket through
// --state-dir, lends B's saved origin to an A worktree that has no usable
// parent — and the bucket cache carries it to the rows that follow.
func TestFind_ProjectName_DeletedLaneRecordsItsProject(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	repoA := newNamedCheckout(t, "repo-a")
	projectA := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoA))
	bucket, err := bucketDirForProject(stateHome, projectA)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// A sibling of repository B whose lane has been deleted: only its metadata,
	// the lane path it recorded, and its saved origin remain.
	repoB := newNamedCheckout(t, "repo-b")
	projectB := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoB))
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	sibling.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectB.ID, "dlg_gone")
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// An originless worktree of repository A with no parent. The only thing in
	// this bucket that could answer is B's recorded lane, and B is not A.
	rowA := schema.SessionMeta{}
	rowA.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectA.ID, "dlg_a")
	if got := projectName(rowA, bucket); got != "" {
		t.Fatalf("projectName(worktree for repo A, with a sibling whose deleted lane records repo B) = %q, want empty", got)
	}

	// B's own worktree in the same bucket still reads B's origin: the deleted
	// lane's recorded project is evidence for B, and the empty answer above is
	// not cached over it.
	rowB := schema.SessionMeta{}
	rowB.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectB.ID, "dlg_b")
	if got, want := projectName(rowB, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(worktree for repo B, same bucket) = %q, want the sibling's saved origin %q", got, want)
	}

	// The same two rows through one shared resolver, in the order that leaked:
	// the conflicting sibling must be neither selected nor cached.
	r := newProjectNameResolver()
	if got := r.projectName(rowA, bucket); got != "" {
		t.Fatalf("projectName(worktree for repo A first) = %q, want empty", got)
	}
	if got, want := r.projectName(rowB, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(worktree for repo B after repo A) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_OwnerRestoreLaneDoesNotInheritEnclosingRepo covers the
// owner fallback when the state directory sits inside checkout A. A deleted
// session-owned lane's originless owner records a restore root that is itself a
// deleted lane of repository B. An unbounded walk from that restore path finds
// A's .git and labels the transcript as A, returning before the parent lookup
// can recover B. The lane root must bound the owner's restore path too, and a
// lane that no longer resolves must leave the parent's evidence to answer.
func TestFind_ProjectName_OwnerRestoreLaneDoesNotInheritEnclosingRepo(t *testing.T) {
	checkoutA := newNamedCheckout(t, "checkout-a")
	stateHome := filepath.Join(checkoutA, "nested-state")
	t.Setenv("XDG_STATE_HOME", stateHome)

	repoB := newNamedCheckout(t, "repo-b")
	projectB := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoB))
	bucket := filepath.Join(stateHome, "evener", "projects", projectB.ID)
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The row is a session-owned lane that has been deleted. Its owner's metadata
	// survived, carries no origin, and records a restore root that is a deleted
	// lane of repository B.
	ownerID := identifier.MustNewSessionID()
	restoreLane := filepath.Join(bucket, "worktrees", projectB.ID, "dlg_restore")
	owner := schema.SessionMeta{ID: ownerID}
	owner.WorktreePath = restoreLane
	owner.WorktreeRestoreRoot = restoreLane
	if err := schema.SaveSessionMeta(bucket, owner); err != nil {
		t.Fatal(err)
	}

	// The row's parent is repository B's own checkout, so its metadata names the
	// project those deleted lanes belonged to.
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.WorkingDir = repoB
	if err := schema.SaveSessionMeta(bucket, parent); err != nil {
		t.Fatal(err)
	}

	row := schema.SessionMeta{ParentSessionID: parent.ID}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "sessions", ownerID, "worktrees", "dlg_row")
	if got, want := projectName(row, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(deleted session lane whose owner recorded a deleted restore lane inside checkout A) = %q, want the parent's %q", got, want)
	}
}

// TestFind_ProjectName_SharedOverrideNamedSessions covers a shared override
// whose own path spells a session-owned layout: --state-dir /srv/sessions/shared
// makes shared/worktrees/<projectID>/<lane> look like a delegate lane of "shared"
// under /srv. The managed reading is the real one, and the project its path
// records is evidence even though the checkout is gone.
func TestFind_ProjectName_SharedOverrideNamedSessions(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "sessions", "shared")
	if err := os.MkdirAll(filepath.Join(shared, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir shared override: %v", err)
	}

	repo := newNamedCheckout(t, "shared-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repo))
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/shared-repo.git"
	parent.EnvInfo.WorkingDir = repo
	if err := schema.SaveSessionMeta(shared, parent); err != nil {
		t.Fatal(err)
	}

	// The deleted managed lane sits directly under the validated bucket.
	row := schema.SessionMeta{ParentSessionID: parent.ID}
	row.EnvInfo.WorkingDir = filepath.Join(shared, "worktrees", project.ID, "dlg_shared")
	if got, want := projectName(row, shared), "shared-repo"; got != want {
		t.Fatalf("projectName(deleted managed lane under a bucket named sessions/shared) = %q, want %q (the managed layout is the real one)", got, want)
	}
}

// TestFind_ProjectName_SharedBucketDoesNotNameAnOwnerlessLane covers a state
// directory this process is configured with whose basename spells a shared
// override: <stateHome>/evener/projects/shared. It sits under the configured
// root, so it is part of the state tree, but its name is not a project ID and
// nothing about it establishes that its sessions served one repository.
//
// A pruned session-owned lane there has no project of its own, no owner and no
// parent, so the only evidence left is any sibling that saved an origin. Taking
// that origin would label the lane with whichever repository last used the
// shared directory. A bucket with no verified per-project scope may not name
// such a lane from an unverified sibling.
func TestFind_ProjectName_SharedBucketDoesNotNameAnOwnerlessLane(t *testing.T) {
	stateHome := transcripttest.PinStateHome(t)

	// Two repositories used the shared directory, which is what makes it shared
	// rather than one project's bucket.
	shared := filepath.Join(stateHome, "evener", "projects", "shared")
	if err := os.MkdirAll(filepath.Join(shared, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir shared bucket: %v", err)
	}
	for _, origin := range []string{
		"git@github.com:owner/first-shared-repo.git",
		"git@github.com:owner/second-shared-repo.git",
	} {
		sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
		sibling.EnvInfo.GitOriginURL = origin
		sibling.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "gone-checkout")
		if err := schema.SaveSessionMeta(shared, sibling); err != nil {
			t.Fatal(err)
		}
	}

	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(shared, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_shared_lane")
	if got := projectName(lane, shared); got != "" {
		t.Fatalf("projectName(pruned lane in a shared bucket whose sessions served several repositories) = %q, want empty: no verified scope ties that origin to this lane", got)
	}

	// Row-specific evidence still answers: a parent in the same shared directory
	// is tied to the lane by the bucket, and its live checkout names the project.
	// The refusal above is about bucket-wide inference, not about the directory
	// becoming unusable.
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.WorkingDir = newNamedCheckout(t, "shared-parent-repo")
	if err := schema.SaveSessionMeta(shared, parent); err != nil {
		t.Fatal(err)
	}
	owned := schema.SessionMeta{ParentSessionID: parent.ID}
	owned.EnvInfo.WorkingDir = filepath.Join(shared, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_parent_row")
	if got, want := projectName(owned, shared), "shared-parent-repo"; got != want {
		t.Fatalf("projectName(pruned lane in a shared bucket whose parent checkout resolves) = %q, want the parent's %q", got, want)
	}
}

// TestFind_ProjectName_VerifiedParentOriginSurvivesItsCheckout covers a deleted
// session-owned lane in another bucket whose parent is verified by matching the
// owner in the lane path, while that parent's own checkout is also gone. The
// parent's saved Git origin names the repository without needing anything on
// disk, so it must still answer.
func TestFind_ProjectName_VerifiedParentOriginSurvivesItsCheckout(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	repoA := newNamedCheckout(t, "repo-a")
	projectA := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoA))
	bucketA, err := bucketDirForProject(stateHome, projectA)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucketA, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	// A second bucket under the same root, so the lane's state dir differs from
	// the bucket the row was discovered in.
	repoB := newNamedCheckout(t, "repo-b")
	projectB := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoB))
	bucketB, err := bucketDirForProject(stateHome, projectB)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucketB, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket B: %v", err)
	}

	// The parent is verified by being the owner encoded in the lane path, and its
	// own checkout is gone: only its saved origin survives. Its own lane is
	// session-owned, so its path records no managed project ID — the case where
	// reading only the checkout leaves no evidence at all.
	parentID := identifier.MustNewSessionID()
	parent := schema.SessionMeta{ID: parentID}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	parent.EnvInfo.WorkingDir = filepath.Join(bucketB, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_parent_lane")
	if err := schema.SaveSessionMeta(bucketA, parent); err != nil {
		t.Fatal(err)
	}

	row := schema.SessionMeta{ParentSessionID: parentID}
	row.EnvInfo.WorkingDir = filepath.Join(bucketB, "sessions", parentID, "worktrees", "dlg_child")
	if got, want := projectName(row, bucketA), "repo-b"; got != want {
		t.Fatalf("projectName(deleted session lane in bucket B whose verified parent's checkout is gone) = %q, want its saved origin %q", got, want)
	}
}

// TestFind_ProjectName_LiveSiblingPointerNamesTheRepository covers a deleted
// managed lane with no usable parent, where the only record of the matching
// repository is a live sibling worktree carrying no saved origin or restore
// root. Its Git pointer still names the main checkout, and that is evidence.
func TestFind_ProjectName_LiveSiblingPointerNamesTheRepository(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	repo := newNamedCheckout(t, "pointer-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repo))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The sibling's own worktree still exists, with a real Git pointer, and its
	// metadata records no origin and no restore root.
	siblingLane := filepath.Join(bucket, "worktrees", project.ID, "dlg_live_sibling")
	gittest.Run(t, repo, "worktree", "add", "-q", siblingLane, "-b", "live-sibling")
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.WorkingDir = siblingLane
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, "dlg_deleted")
	if got, want := projectName(row, bucket), "pointer-repo"; got != want {
		t.Fatalf("projectName(deleted lane whose only evidence is a live sibling pointer) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_DanglingGitSymlinkLeavesOriginEligible covers a sibling
// that recorded /repo/pkg, where /repo/.git is now a dangling symlink. The walk
// stops at the refused entry, which must not be read as "pkg is a non-Git
// project of its own": that would name a different project than the sibling's
// saved origin and reject the origin as conflicting evidence.
func TestFind_ProjectName_DanglingGitSymlinkLeavesOriginEligible(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	repo := newNamedCheckout(t, "repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repo))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// A subdirectory of the recorded checkout, with the checkout's .git replaced
	// by a symlink that resolves to nothing.
	pkg := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatalf("mkdir pkg: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}
	if err := os.Symlink(filepath.Join(repo, "gone-git"), filepath.Join(repo, ".git")); err != nil {
		t.Fatalf("symlink .git: %v", err)
	}

	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/repo.git"
	sibling.EnvInfo.WorkingDir = pkg
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, "dlg_dangling")
	if got, want := projectName(row, bucket), "repo"; got != want {
		t.Fatalf("projectName(deleted lane whose sibling records a checkout with a dangling .git) = %q, want its saved origin %q", got, want)
	}
}

// TestFind_ProjectName_BucketDecodedOnceAcrossRows covers the cost the review
// measured: several originless deleted lanes from one bucket. Every row needs
// the bucket's session metadata to look for a sibling label, and rereading it
// per row decodes the same directory once per result. The snapshot discovery
// already took is what the resolver must use.
func TestFind_ProjectName_BucketDecodedOnceAcrossRows(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	repo := newNamedCheckout(t, "once-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repo))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	// A sibling that records only an origin: it labels every row, so each row is
	// resolved through the sibling scan rather than short-circuiting early.
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/once-repo.git"
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	rows := []findCandidate{}
	for i := range 5 {
		row := schema.SessionMeta{}
		row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, fmt.Sprintf("dlg_row_%d", i))
		rows = append(rows, findCandidate{meta: row, bucketDir: bucket})
	}

	// Discovery's snapshot, taken once, is what the resolver is given.
	metas, err := schema.ListSessionMetas(bucket)
	if err != nil {
		t.Fatal(err)
	}
	resolver := newProjectNameResolver(map[string][]schema.SessionMeta{bucket: metas})

	// Take the bucket's sessions dir away. Any resolver that rereads the bucket
	// now finds nothing and answers empty; one that uses discovery's snapshot
	// still labels every row. This is the read count, made observable.
	if err := os.RemoveAll(filepath.Join(bucket, "sessions")); err != nil {
		t.Fatalf("remove sessions: %v", err)
	}
	for _, c := range rows {
		if got, want := resolver.projectName(c.meta, bucket), "once-repo"; got != want {
			t.Fatalf("projectName(row from a supplied snapshot) = %q, want %q (the bucket must be read once, not once per row)", got, want)
		}
	}
}

// TestFind_ProjectName_ReusesOneStructuralLookupPerDirectory covers the cost a
// search pays for several results from one checkout: every row resolves its
// recorded working directory through the same Git-layout walk, and the walk is
// identical. The resolver keeps one complete answer per directory for the life
// of one search, so the second row reuses the first row's lookup. The label
// cannot tell one walk from two; the diagnostic counter can.
func TestFind_ProjectName_ReusesOneStructuralLookupPerDirectory(t *testing.T) {
	t.Run("live checkout", func(t *testing.T) {
		checkout := newNamedCheckout(t, "same-checkout")
		// Records point at a subdirectory, so the label cannot pass by echoing the
		// recorded directory's own basename: only the checkout's root names the
		// project, and the walk has to climb to it.
		recorded := filepath.Join(checkout, "sub")
		if err := os.MkdirAll(recorded, 0o755); err != nil {
			t.Fatalf("mkdir sub: %v", err)
		}
		bucket := t.TempDir()
		rowA := schema.SessionMeta{ID: identifier.MustNewSessionID()}
		rowA.EnvInfo.WorkingDir = recorded
		rowB := schema.SessionMeta{ID: identifier.MustNewSessionID()}
		rowB.EnvInfo.WorkingDir = recorded

		// One resolver per search: find labels every result row through it.
		r := newProjectNameResolver()
		if got := r.projectName(rowA, bucket); got != "same-checkout" {
			t.Fatalf("projectName(first row recording %q) = %q, want same-checkout", recorded, got)
		}
		if got := r.projectName(rowB, bucket); got != "same-checkout" {
			t.Fatalf("projectName(second row recording %q) = %q, want same-checkout", recorded, got)
		}
		if r.mainRootLookups != 1 {
			t.Fatalf("two rows recording one directory took %d structural lookups, want 1: the second row repeated the first row's walk", r.mainRootLookups)
		}
	})

	t.Run("refused entry is preserved", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "refused-checkout")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		// A .git entry that exists and cannot be used: a symlink to nothing. That
		// is a refusal, not the absence of a repository.
		if err := os.Symlink(filepath.Join(dir, "gone-git"), filepath.Join(dir, ".git")); err != nil {
			t.Fatalf("symlink .git: %v", err)
		}

		r := newProjectNameResolver()
		for i := range 2 {
			root, refused := r.mainRootOutcome(dir)
			if root != "" || !refused {
				t.Fatalf("mainRootOutcome(refused checkout), call %d = (%q, %v), want (\"\", true): the memo must keep refusal as its own answer, not collapse it to absence", i+1, root, refused)
			}
		}
		if r.mainRootLookups != 1 {
			t.Fatalf("two lookups of one refused directory took %d structural lookups, want 1", r.mainRootLookups)
		}
	})
}

// TestFind_ProjectName_ResolvesFallbackSpellingBeforeTheWalk covers a recorded
// path that cannot be resolved as a whole because a component in it was removed
// after the record was written. identifier.ResolveClean then falls back to a
// lexical Clean, and that spelling can still name a symlink: "alias/build/.."
// cleans to "alias". A walk started from the alias climbs its lexical parents
// and misses the checkout the link points into, so the fallback spelling must be
// resolved once more before it becomes the memo key and the walk's start.
func TestFind_ProjectName_ResolvesFallbackSpellingBeforeTheWalk(t *testing.T) {
	base := t.TempDir()
	checkout := filepath.Join(base, "real-checkout")
	if err := os.MkdirAll(filepath.Join(checkout, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir checkout: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(checkout, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(filepath.Join(checkout, "sub"), alias); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}
	// "build" never existed, so the whole path cannot resolve; Clean cancels
	// "build/.." and leaves the alias's own spelling.
	recorded := alias + string(filepath.Separator) + "build" + string(filepath.Separator) + ".."

	got, _, ok, _, _ := newProjectNameResolver().projectAt(recorded, t.TempDir())
	if !ok || got != identifier.ResolveClean(checkout) {
		t.Fatalf("projectAt(recorded %q) = %q, ok=%v, want %q: the fallback spelling names a symlink and must be resolved before the walk", recorded, got, ok, identifier.ResolveClean(checkout))
	}
}

// Transcript search reads a lane whose path records a project as that
// project's, so a deleted lane is not labeled with its own name.
func TestProjectNameOfADeletedLaneUnderAProjectID(t *testing.T) {
	stateRoot := filepath.Join(transcripttest.PinStateHome(t), "evener")
	projectID := identifier.ProjectFromCanonicalPath(filepath.Join(stateRoot, "checkout")).ID
	bucket := filepath.Join(stateRoot, "projects", projectID)
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:acme/widgets.git"
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatalf("save sibling meta: %v", err)
	}
	custom := tempDirUnder(t, "worktree-dir-*")
	linked := filepath.Join(custom, "link")
	if err := os.Symlink(custom, linked); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	for name, tc := range map[string]struct{ setting, dir string }{
		"state root":                          {"", filepath.Join(stateRoot, "worktrees")},
		"absolute worktree_dir":               {custom, custom},
		"worktree_dir through a link":         {linked, custom},
		"worktree_dir in another repo's tree": {filepath.Join(custom, "other", ".worktrees"), filepath.Join(custom, "other", ".worktrees")},
	} {
		var deleted schema.SessionMeta
		deleted.Config.WorktreeDir = tc.setting
		deleted.EnvInfo.WorkingDir = filepath.Join(tc.dir, projectID, "gone", "lane")
		if got := projectName(deleted, bucket); got != "widgets" {
			t.Errorf("%s: projectName = %q, want widgets", name, got)
		}

		// Another project's lane is not this bucket's to name.
		deleted.EnvInfo.WorkingDir = filepath.Join(tc.dir, identifier.ProjectFromCanonicalPath(custom).ID, "gone-lane")
		if got := projectName(deleted, bucket); got != "" {
			t.Errorf("%s: projectName of another project's lane = %q, want none", name, got)
		}
	}
}

// A relative worktree_dir matches no built-in worktree layout; the session's
// saved setting is what says a deleted lane under it belonged to the checkout.
func TestProjectNameOfADeletedLaneUnderTheSessionsWorktreeDir(t *testing.T) {
	t.Parallel()
	checkout := filepath.Join(tempDirUnder(t, "worktree-gone-*"), "widgets")
	var deleted schema.SessionMeta
	deleted.Config.WorktreeDir = "trees/evener"
	deleted.EnvInfo.WorkingDir = filepath.Join(checkout, "trees", "evener", "gone-lane")

	if got := projectName(deleted); got != "widgets" {
		t.Fatalf("projectName = %q, want widgets", got)
	}
}
