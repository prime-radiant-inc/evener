package transcriptsearch

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

func TestFind_ProjectName_ManagedLaneNeedsParentNamingItsProject(t *testing.T) {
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
	if want := projectA.ID; filepath.Base(bucket) != want {
		t.Fatalf("fixture bucket %q does not encode project %q", filepath.Base(bucket), want)
	}

	// The parent's own live checkout canonicalises to the bucket's project, so it
	// identifies the lane and names it.
	parentID := identifier.MustNewSessionID()
	parent := schema.SessionMeta{ID: parentID}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-a.git"
	parent.EnvInfo.WorkingDir = repoA
	if err := schema.SaveSessionMeta(bucket, parent); err != nil {
		t.Fatal(err)
	}
	row := schema.SessionMeta{ParentSessionID: parentID}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectA.ID, "dlg_named")
	if got, want := projectName(row, bucket), "repo-a"; got != want {
		t.Fatalf("projectName(managed lane of A with a parent that names A) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_SiblingRestoreRootBasenameFallback covers an eligible
// sibling whose only surviving record is a WorktreeRestoreRoot naming an
// ordinary directory that has since moved. The recording is the evidence, so the
// recorded basename answers: dropping it leaves an otherwise unlabeled lane with
// nothing, which is the fallback the resolver promises to preserve. A state
// lane's leaf is excluded — it is a lane name, never a repository name.
func TestFind_ProjectName_SiblingRestoreRootBasenameFallback(t *testing.T) {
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

	// The sibling records nothing but a restore root in an ordinary directory
	// under the same project, and that directory is removed before the search.
	ordinary := filepath.Join(t.TempDir(), "moved-ordinary-repo")
	if err := os.MkdirAll(ordinary, 0o755); err != nil {
		t.Fatalf("mkdir ordinary: %v", err)
	}
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID(), WorktreeRestoreRoot: ordinary}
	sibling.EnvInfo.WorkingDir = ordinary
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(ordinary); err != nil {
		t.Fatalf("remove ordinary: %v", err)
	}

	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectA.ID, "dlg_restore_only")
	if got, want := projectName(lane, bucket), "moved-ordinary-repo"; got != want {
		t.Fatalf("projectName(lane whose only sibling records a moved ordinary restore root) = %q, want the recorded basename %q", got, want)
	}

	// A sibling whose restore root is a deleted STATE lane must stay silent: its
	// leaf is a lane name. A second project gives this half its own bucket, so
	// the ordinary sibling above is not an alternative answer.
	repoC := newNamedCheckout(t, "repo-c")
	projectC := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoC))
	bucket2, err := bucketDirForProject(stateHome, projectC)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if bucket2 == bucket {
		t.Fatalf("fixture buckets collided at %q", bucket)
	}
	if err := os.MkdirAll(filepath.Join(bucket2, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	laneSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	laneSibling.WorktreeRestoreRoot = filepath.Join(bucket2, "worktrees", projectC.ID, "dlg_deleted_restore")
	laneSibling.EnvInfo.WorkingDir = laneSibling.WorktreeRestoreRoot
	if err := schema.SaveSessionMeta(bucket2, laneSibling); err != nil {
		t.Fatal(err)
	}
	lane2 := schema.SessionMeta{}
	lane2.EnvInfo.WorkingDir = filepath.Join(bucket2, "worktrees", projectC.ID, "dlg_only_lane_sibling")
	if got := projectName(lane2, bucket2); got != "" {
		t.Fatalf("projectName(lane whose only sibling records a deleted state lane) = %q, want empty (a lane leaf is not a project)", got)
	}
}

// TestFind_ProjectName_RowAnswersIndependentOfOrder covers the property a
// bucket-wide sibling cache used to break. The resolver is shared across result
// rows, so a cached label keyed by the bucket alone could be served to a later
// row that had a different answer of its own. The resolver is given discovery's
// snapshot here, so the cache is active and the row answers must still be
// decided only by their own evidence and the bucket's, never by which rows
// preceded them.
func TestFind_ProjectName_RowAnswersIndependentOfOrder(t *testing.T) {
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

	// One sibling from another repository: it labels a session-owned row, and it
	// must not label a managed lane of this bucket's project.
	other := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	other.EnvInfo.GitOriginURL = "git@github.com:owner/other-repo.git"
	other.EnvInfo.WorkingDir = newNamedCheckout(t, "other-repo")
	if err := schema.SaveSessionMeta(bucket, other); err != nil {
		t.Fatal(err)
	}
	snapshot := discoverySnapshot(t, bucket)

	managed := schema.SessionMeta{}
	managed.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectA.ID, "dlg_managed")
	session := schema.SessionMeta{}
	session.EnvInfo.WorkingDir = filepath.Join(bucket, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_session")

	// Alone first, then after the other row, then the reverse. Every row must
	// return exactly what it returns alone.
	const wantSession = "other-repo"
	forward := newProjectNameResolver(snapshot)
	if got, want := forward.projectName(session, bucket), wantSession; got != want {
		t.Fatalf("projectName(session-owned row, first) = %q, want %q", got, want)
	}
	if got := forward.projectName(managed, bucket); got != "" {
		t.Fatalf("projectName(managed lane after a session-owned row) = %q, want empty (the sibling names another project)", got)
	}
	backward := newProjectNameResolver(snapshot)
	if got := backward.projectName(managed, bucket); got != "" {
		t.Fatalf("projectName(managed lane, first) = %q, want empty", got)
	}
	if got, want := backward.projectName(session, bucket), wantSession; got != want {
		t.Fatalf("projectName(session-owned row after a managed row) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_SavedOriginOutranksCheckoutName covers the sibling
// precedence the two-pass scan established: a saved Git origin and an explicit
// restore root record the repository, while a checkout name is a directory that
// merely happens to resolve to one. When both answer for the same bucket they can
// disagree — a second checkout of the repository under another directory name —
// and the record must win regardless of which row the scan reaches first.
// Ranking them equally lets scan order decide the label.
//
// The row is session-owned rather than a managed lane, which is what makes the
// two candidates competitors at all: a managed lane's recorded project ID filters
// out any checkout that resolves to a different project, so only an unfiltered
// row can be answered by a checkout name that disagrees with an origin.
func TestFind_ProjectName_SavedOriginOutranksCheckoutName(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	repo := newNamedCheckout(t, "recorded-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repo))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// A real checkout under a different directory name. It has no restore root of
	// its own, so the only thing it can supply is the main root its .git layout
	// resolves to — which is itself, under that other name.
	copyCheckout := newNamedCheckout(t, "checkout-copy")
	checkoutSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	checkoutSibling.EnvInfo.WorkingDir = copyCheckout

	originSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	originSibling.EnvInfo.GitOriginURL = "git@github.com:owner/recorded-repo.git"
	originSibling.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "deleted-checkout")

	// The checkout sibling is presented FIRST, which is the order that makes an
	// equal rank answer with the directory name.
	resolver := newProjectNameResolver(map[string][]schema.SessionMeta{
		bucket: {checkoutSibling, originSibling},
	})

	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_precedence")
	if got, want := resolver.projectName(row, bucket), "recorded-repo"; got != want {
		t.Fatalf("projectName(session-owned lane with a resolving checkout sibling and an origin sibling) = %q, want the recorded origin's %q", got, want)
	}
}

// TestFind_ProjectName_LegacyBucketKeepsOriginOnlySiblingFallback covers the
// conditions of the legacy-bucket rule at once, because they are one
// classification and a test for each would let some of them rot.
//
// A bucket under the configured state root whose basename is not a project ID
// records no project. That is UNKNOWN, not conflicting: treating the unknown ID
// as a conflict marked every lane stored there foreign and threw away the
// bucket-wide fallback a legacy bucket genuinely supports.
//
// An unverified label — a sibling's saved origin, which states no project the row
// can check against — is licensed by verified per-project scope, and a legacy
// bucket has none. So such a label answers a row that asks only for a name, where
// there is no project to contradict, and does not answer a managed lane that
// records its own project. Without that distinction a pruned lane inherited a
// different repository's origin from a bucket that had merely been pointed at.
//
// The remaining conditions stay in force and are asserted here rather than
// assumed: a sibling that positively names a DIFFERENT project is still rejected,
// and a flat override outside the configured root is still ineligible even when
// its basename happens to look like a project ID.
func TestFind_ProjectName_LegacyBucketKeepsOriginOnlySiblingFallback(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	// A legacy bucket: under the configured root, basename is not a project ID.
	legacy := filepath.Join(stateHome, "evener", "projects", "legacy-shared-bucket")
	if err := os.MkdirAll(filepath.Join(legacy, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir legacy bucket: %v", err)
	}
	if err := identifier.ValidateProjectID(filepath.Base(legacy)); err == nil {
		t.Fatalf("fixture basename %q is a valid project ID, so it cannot exercise the legacy case", filepath.Base(legacy))
	}

	// An origin-only sibling: the only thing the bucket can say about its project.
	originOnly := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	originOnly.EnvInfo.GitOriginURL = "git@github.com:owner/legacy-repo.git"
	originOnly.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "deleted-checkout")
	if err := schema.SaveSessionMeta(legacy, originOnly); err != nil {
		t.Fatal(err)
	}

	// A managed lane records a project in its path, so it compares IDs. The
	// sibling states none and the bucket has no verified scope, so nothing ties
	// this origin to that project and the lane gets no label.
	laneProject := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(newNamedCheckout(t, "legacy-repo")))
	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(legacy, "worktrees", laneProject.ID, "dlg_legacy")
	if got := projectName(lane, legacy); got != "" {
		t.Fatalf("projectName(managed lane in a legacy bucket with an unverified origin sibling) = %q, want empty: an unverified label needs verified per-project scope", got)
	}

	// A session-owned lane records no project, so it asks only for a name and
	// there is nothing to contradict. The legacy bucket's origin-only sibling is
	// exactly the evidence such a row has, and it still answers.
	sessionOwned := schema.SessionMeta{}
	sessionOwned.EnvInfo.WorkingDir = filepath.Join(legacy, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_legacy_name_only")
	if got, want := projectName(sessionOwned, legacy), "legacy-repo"; got != want {
		t.Fatalf("projectName(session-owned lane in a legacy bucket with an origin-only sibling) = %q, want %q (an unknown bucket project is not a conflict for a name-only row)", got, want)
	}

	// Condition two: a sibling that POSITIVELY names a different project is still
	// rejected, legacy bucket or not. A fresh legacy bucket keeps the origin-only
	// sibling from answering.
	legacy2 := filepath.Join(stateHome, "evener", "projects", "legacy-shared-bucket-two")
	if err := os.MkdirAll(filepath.Join(legacy2, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir second legacy bucket: %v", err)
	}
	conflicting := schema.SessionMeta{ID: identifier.MustNewSessionID(), WorktreeRestoreRoot: newNamedCheckout(t, "intruder-repo")}
	conflicting.EnvInfo.WorkingDir = conflicting.WorktreeRestoreRoot
	if err := schema.SaveSessionMeta(legacy2, conflicting); err != nil {
		t.Fatal(err)
	}
	lane2 := schema.SessionMeta{}
	lane2.EnvInfo.WorkingDir = filepath.Join(legacy2, "worktrees", laneProject.ID, "dlg_legacy_conflict")
	if got := projectName(lane2, legacy2); got != "" {
		t.Fatalf("projectName(legacy bucket lane whose only sibling names another project) = %q, want empty", got)
	}

	// Condition three: a flat override outside the configured root is ineligible
	// even when its basename is a valid project ID, which is what a date-stamped
	// --state-dir looks like.
	flat := filepath.Join(t.TempDir(), laneProject.ID)
	if err := os.MkdirAll(filepath.Join(flat, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir flat: %v", err)
	}
	flatSibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	flatSibling.EnvInfo.GitOriginURL = "git@github.com:owner/legacy-repo.git"
	flatSibling.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "deleted-checkout-flat")
	if err := schema.SaveSessionMeta(flat, flatSibling); err != nil {
		t.Fatal(err)
	}
	flatLane := schema.SessionMeta{}
	flatLane.EnvInfo.WorkingDir = filepath.Join(flat, "worktrees", laneProject.ID, "dlg_flat")
	if got := projectName(flatLane, flat); got != "" {
		t.Fatalf("projectName(lane in a flat override whose basename looks like a project ID) = %q, want empty (inference is ineligible outside the configured root)", got)
	}
}

// TestFind_ProjectName_LegacyBucketOriginOnlyNeedsMatchingProjectID covers the
// remaining hole in the flat-state guard. A bucket under the configured root
// whose name fails ValidateProjectID is classified legacy, and legacy evidence
// covers an UNVERIFIED origin: one whose sibling records no project the row can
// check against. A pruned lane that records its own project would then take a
// different repository's saved origin, because nothing tied that origin to this
// project.
//
// Independently verified per-project scope is what has to license an unverified
// label. A legacy bucket has none, so its origin-only sibling stays evidence only
// for rows that do not compare project IDs. The bucket remains searchable: a bare
// session ID in it is still found and still gets this label.
func TestFind_ProjectName_LegacyBucketOriginOnlyNeedsMatchingProjectID(t *testing.T) {
	stateHome := transcripttest.PinStateHome(t)

	// A legacy bucket: under the configured root, basename is not a project ID.
	legacy := filepath.Join(stateHome, "evener", "projects", "legacy-shared-scope")
	if err := os.MkdirAll(filepath.Join(legacy, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir legacy bucket: %v", err)
	}
	if err := identifier.ValidateProjectID(filepath.Base(legacy)); err == nil {
		t.Fatalf("fixture basename %q is a valid project ID, so it cannot exercise the legacy case", filepath.Base(legacy))
	}

	// The only sibling is another repository's saved origin, and its checkout is
	// gone so nothing resolves to supply a project ID.
	foreign := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	foreign.EnvInfo.GitOriginURL = "git@github.com:owner/other-repository.git"
	foreign.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "gone-other-checkout")
	if err := schema.SaveSessionMeta(legacy, foreign); err != nil {
		t.Fatal(err)
	}

	// The lane records its own project in its path and no owner, so its record
	// can be checked against a candidate's project ID — and this candidate states
	// none.
	laneProject := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(newNamedCheckout(t, "lane-own-repository")))
	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(legacy, "worktrees", laneProject.ID, "dlg_scoped")
	if got := projectName(lane, legacy); got != "" {
		t.Fatalf("projectName(pruned lane in a legacy bucket whose only sibling records another repository's origin) = %q, want empty: an unverified label needs verified per-project scope", got)
	}
}

// TestFind_ProjectName_EmptyOriginBasenameDoesNotBlockTheScan covers a sibling
// whose saved origin ends in "/.git", which this resolver reads as a local path
// and whose last segment after stripping ".git" is empty. Such an origin states
// no repository name at all, so it is no evidence — and no evidence must not
// stand in front of the sibling after it or of a restore root that does name
// something.
//
// A name-only row also takes the origin-first pass, so the empty name is tried
// there first: returning it would answer the row with "" and stop the scan before
// any usable sibling was read.
func TestFind_ProjectName_EmptyOriginBasenameDoesNotBlockTheScan(t *testing.T) {
	stateHome := transcripttest.PinStateHome(t)

	bucket, err := bucketDirForProject(stateHome,
		identifier.ProjectFromCanonicalPath(identifier.ResolveClean(newNamedCheckout(t, "useful-repo"))))
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The unusable origin is written FIRST, so a scan that stops at it never
	// reaches the sibling that can answer.
	empty := schema.SessionMeta{ID: identifier.MustNewSessionID(), UpdatedAt: time.Now().Add(time.Hour).UTC()}
	empty.EnvInfo.GitOriginURL = "/srv/mirror/checkout/.git"
	empty.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "gone-empty-origin-checkout")
	if err := schema.SaveSessionMeta(bucket, empty); err != nil {
		t.Fatal(err)
	}

	// The sibling that can answer, with its checkout gone so only its recorded
	// restore root names a repository.
	usable := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	usable.WorktreeRestoreRoot = filepath.Join(testfs.CanonicalTempDir(t), "usable-restore-repo")
	usable.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "gone-usable-checkout")
	if err := schema.SaveSessionMeta(bucket, usable); err != nil {
		t.Fatal(err)
	}

	// A name-only row: a pruned ownerless lane with no project of its own.
	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", "dlg_empty_origin")
	if got, want := projectName(row, bucket), "usable-restore-repo"; got != want {
		t.Fatalf("projectName(pruned lane beside a sibling whose origin names nothing and one whose restore root does) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_ClassifiesWhereThePathReallyIs covers the two ways the
// resolver used to decide what kind of path it had from the path's spelling
// rather than from where it points, in one fixture because they are one
// classification.
//
// M3: a sibling records a working directory that is a symlink to a repository
// subdirectory. Walking the symlink's lexical parents misses the repository's
// .git, so the later canonicalization hands the subdirectory a project of its
// own and a deleted managed lane rejects the sibling's valid saved origin as
// conflicting evidence.
//
// M4: a configured state directory sits inside repository A's own .worktrees
// checkout. Every lane in it therefore has an ancestral ".worktrees" segment, and
// the in-repo marker fallback names A — before the lane's verified parent can
// name the project the lane actually belongs to. A path already classified as a
// state lane must not fall through to an ancestry-based marker.
func TestFind_ProjectName_ClassifiesWhereThePathReallyIs(t *testing.T) {
	// The state directory lives inside checkout A, which is what gives every lane
	// below it an ancestral ".worktrees" segment.
	checkoutA := newNamedCheckout(t, "repo-a")
	stateHome := filepath.Join(checkoutA, ".worktrees", "state")
	t.Setenv("XDG_STATE_HOME", stateHome)

	repoB := newNamedCheckout(t, "repo-b")
	projectB := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoB))
	bucket := filepath.Join(stateHome, "evener", "projects", projectB.ID)
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// M3's sibling: repo B has a subdirectory "pkg", and the sibling records a
	// SYMLINK to it rather than the path itself.
	repoSub := filepath.Join(repoB, "pkg")
	if err := os.MkdirAll(repoSub, 0o755); err != nil {
		t.Fatalf("mkdir repo sub: %v", err)
	}
	aliasParent := t.TempDir()
	alias := filepath.Join(aliasParent, "aliased-subdir")
	if err := os.Symlink(repoSub, alias); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	sibling.EnvInfo.WorkingDir = alias
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// The row is a deleted managed lane for B with no owner metadata and no parent,
	// so the sibling's saved origin is the only thing that can name it.
	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectB.ID, "dlg_aliased")
	if got, want := projectName(lane, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(deleted lane whose only sibling records a symlinked subdirectory) = %q, want the sibling's saved origin %q", got, want)
	}

	// M4's fixture: the same arrangement, but with an originless lane whose
	// verified parent names B. The enclosing checkout A must not answer for it,
	// even though A's ".worktrees" is an ancestor of the lane path.
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	parent.EnvInfo.WorkingDir = repoB
	if err := schema.SaveSessionMeta(bucket, parent); err != nil {
		t.Fatal(err)
	}
	orphan := schema.SessionMeta{ParentSessionID: parent.ID}
	orphan.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectB.ID, "dlg_orphan")
	if got, want := projectName(orphan, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(deleted lane inside a state dir under another checkout's .worktrees) = %q, want its parent's %q (not the enclosing checkout)", got, want)
	}
}

// TestFind_ProjectName_SiblingScanSkippedWhenRowEvidenceWins covers the cost the
// review measured: several originless deleted lanes from one bucket, each already
// answered by its own owner, still walked every sibling's recorded checkout. The
// scan is bucket-wide, so that is one checkout resolution per sibling per row.
//
// The assertion is on the work, not on the answer: an answer cannot distinguish
// the two implementations, because row-specific evidence outranks the bucket
// whatever the scan says. siblingEvidence is only built when the scan actually
// runs, so an empty map after an owner-resolved row proves the scan was skipped.
// The last case proves the short-circuit is not a blanket suppression.
func TestFind_ProjectName_SiblingScanSkippedWhenRowEvidenceWins(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	repo := newNamedCheckout(t, "owner-named-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repo))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	ownerID := identifier.MustNewSessionID()
	owner := schema.SessionMeta{ID: ownerID}
	owner.EnvInfo.GitOriginURL = "git@github.com:owner/owner-named-repo.git"
	if err := schema.SaveSessionMeta(bucket, owner); err != nil {
		t.Fatal(err)
	}

	// Discovery's snapshot, which is the case that reuses sibling evidence. It is
	// also what makes the reuse observable: without a snapshot nothing is
	// remembered, deliberately, so a later write cannot be masked by stale work.
	metas, err := schema.ListSessionMetas(bucket)
	if err != nil {
		t.Fatal(err)
	}
	resolver := newProjectNameResolver(map[string][]schema.SessionMeta{bucket: metas})
	row := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "sessions", ownerID, "worktrees", "dlg_owned")
	if got, want := resolver.projectName(row, bucket), "owner-named-repo"; got != want {
		t.Fatalf("projectName(owner-resolved row) = %q, want the owner's %q", got, want)
	}
	for _, key := range []siblingEvidenceKey{{bucketDir: bucket}, {bucketDir: bucket, needProjectID: true}} {
		if _, scanned := resolver.siblingEvidence[key]; scanned {
			t.Fatalf("owner-resolved row built the bucket's sibling evidence (%#v): the scan ran for a row that needed nothing from it", key)
		}
	}

	// The short-circuit must not suppress a row that genuinely needs the scan.
	unowned := schema.SessionMeta{}
	unowned.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, "dlg_unowned")
	if got, want := resolver.projectName(unowned, bucket), "owner-named-repo"; got != want {
		t.Fatalf("projectName(unowned lane needing the sibling scan) = %q, want %q", got, want)
	}
	// This lane carries a project ID in its path, so the snapshot it needs is the
	// one that resolves each sibling's ID for comparison.
	if _, scanned := resolver.siblingEvidence[siblingEvidenceKey{bucketDir: bucket, needProjectID: true}]; !scanned {
		t.Fatalf("lane with no row-specific evidence did not build the bucket's sibling evidence: the scan was suppressed for a row that needed it")
	}
}

// TestFind_ProjectName_SymlinkedSessionsDoesNotPanicOnFirstSiblingLookup drives
// the interleaving the review named: candidate discovery sees a real sessions/
// directory, the directory is replaced with a symlink, and the first sibling
// lookup then rejects it. The rejection must skip sibling inference, not write
// through an unallocated map — a guard that panics is worse than the layout it
// guards.
//
// The map is populated at construction precisely so this ordering cannot matter,
// so the test asserts both halves: the lookup returns no evidence and does not
// panic, and a bucket that was never refused still gets its evidence.
func TestFind_ProjectName_SymlinkedSessionsDoesNotPanicOnFirstSiblingLookup(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	repo := newNamedCheckout(t, "replaced-sessions-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repo))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	sessionsDir := filepath.Join(bucket, "sessions")
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/replaced-sessions-repo.git"
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// Discovery's snapshot is taken while sessions/ is a real directory. This is
	// the snapshot a search would hold when the directory is swapped underneath it.
	metas, err := schema.ListSessionMetas(bucket)
	if err != nil {
		t.Fatal(err)
	}

	// Swap the real directory for a symlink pointing at another directory that
	// does hold metadata, which is the layout the guard exists to reject.
	elsewhere := t.TempDir()
	if err := os.MkdirAll(filepath.Join(elsewhere, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir elsewhere: %v", err)
	}
	if err := os.RemoveAll(sessionsDir); err != nil {
		t.Fatalf("remove sessions: %v", err)
	}
	if err := os.Symlink(filepath.Join(elsewhere, "sessions"), sessionsDir); err != nil {
		t.Fatalf("symlink sessions: %v", err)
	}

	resolver := newProjectNameResolver(map[string][]schema.SessionMeta{bucket: metas})
	// A lane with no row-specific evidence reaches the sibling lookup, which is
	// the first thing to notice the swap. It must return empty, not panic.
	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, "dlg_swapped")
	if got := resolver.projectName(lane, bucket); got != "" {
		t.Fatalf("projectName(lane whose bucket sessions/ became a symlink) = %q, want empty (inference skipped, not served from the linked directory)", got)
	}

	// The refusal is memoized per bucket and must not leak to a healthy bucket.
	healthyRepo := newNamedCheckout(t, "healthy-repo")
	healthyProject := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(healthyRepo))
	healthy, err := bucketDirForProject(stateHome, healthyProject)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if healthy == bucket {
		t.Fatalf("fixture buckets collided at %q", bucket)
	}
	if err := os.MkdirAll(filepath.Join(healthy, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir healthy sessions: %v", err)
	}
	healthySibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	healthySibling.EnvInfo.GitOriginURL = "git@github.com:owner/healthy-repo.git"
	if err := schema.SaveSessionMeta(healthy, healthySibling); err != nil {
		t.Fatal(err)
	}
	healthyLane := schema.SessionMeta{}
	healthyLane.EnvInfo.WorkingDir = filepath.Join(healthy, "worktrees", healthyProject.ID, "dlg_healthy")
	if got, want := resolver.projectName(healthyLane, healthy), "healthy-repo"; got != want {
		t.Fatalf("projectName(lane in an untouched bucket after another bucket was refused) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_SymlinkedLaneKeepsItsBoundedWalk covers a recorded
// working directory that is a symlink to a state lane whose own directory
// survives but whose .git entry is gone. The lane check is what chooses the walk
// boundary, so classifying the alias rather than what it points to means the path
// is not seen as a lane at all: the walk is unbounded, climbs out of the lane,
// and names the repository enclosing the state directory before the verified
// parent is consulted.
//
// The state directory lives inside another checkout's .worktrees precisely so the
// unbounded walk has a wrong answer available; with the walk correctly bounded
// the parent's project is what answers.
func TestFind_ProjectName_SymlinkedLaneKeepsItsBoundedWalk(t *testing.T) {
	checkoutA := newNamedCheckout(t, "repo-a")
	stateHome := filepath.Join(checkoutA, ".worktrees", "state")
	t.Setenv("XDG_STATE_HOME", stateHome)

	repoB := newNamedCheckout(t, "repo-b")
	projectB := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoB))
	bucket := filepath.Join(stateHome, "evener", "projects", projectB.ID)
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The parent names project B, so it is the evidence that must answer.
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	parent.EnvInfo.WorkingDir = repoB
	if err := schema.SaveSessionMeta(bucket, parent); err != nil {
		t.Fatal(err)
	}

	// The lane's own directory survives, with no .git entry, so its own pointer
	// cannot resolve it. The row records the lane through a symlink.
	laneDir := filepath.Join(bucket, "worktrees", projectB.ID, "dlg_symlinked")
	if err := os.MkdirAll(laneDir, 0o755); err != nil {
		t.Fatalf("mkdir lane: %v", err)
	}
	aliasParent := t.TempDir()
	alias := filepath.Join(aliasParent, "lane-alias")
	if err := os.Symlink(laneDir, alias); err != nil {
		t.Fatalf("symlink lane alias: %v", err)
	}

	row := schema.SessionMeta{ParentSessionID: parent.ID}
	row.EnvInfo.WorkingDir = alias
	if got, want := projectName(row, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(row recording a symlink to a deleted-checkout lane) = %q, want its parent's %q (not the repository enclosing the state dir)", got, want)
	}
}

// TestFind_ProjectName_MissingSubdirOfSymlinkedLaneKeepsItsBounds covers a
// recorded working directory that names a DELETED subdirectory of a surviving
// lane, with the state home reached through a symlink.
//
// Full symlink resolution leaves the missing path in its original spelling while
// resolving the existing lane root to its physical spelling, so the two never
// compare equal: the walk does not stop at the lane root. If the lane has also
// lost its .git entry there is nothing to stop it, and it labels the transcript
// with the checkout that encloses the state directory — a repository the session
// never ran in.
//
// Resolving the existing prefix of both paths, the way sameBucket already does,
// keeps them comparable, so containment holds and the answer comes from the
// lane's verified parent instead.
func TestFind_ProjectName_MissingSubdirOfSymlinkedLaneKeepsItsBounds(t *testing.T) {
	// The enclosing checkout is what an escaped walk would answer with. Both the
	// physical state home AND the link live inside it, so a walk that climbs the
	// link's lexical parents reaches the checkout's own .git. A link placed
	// outside any repository would let the same escape return nothing and prove
	// nothing.
	checkoutA := newNamedCheckout(t, "enclosing-repo")
	physical := filepath.Join(checkoutA, "state")
	if err := os.MkdirAll(physical, 0o755); err != nil {
		t.Fatalf("mkdir physical state home: %v", err)
	}
	linkedHome := filepath.Join(checkoutA, "state-home-link")
	if err := os.Symlink(physical, linkedHome); err != nil {
		t.Fatalf("symlink state home: %v", err)
	}
	t.Setenv("XDG_STATE_HOME", linkedHome)

	repoB := newNamedCheckout(t, "repo-b")
	projectB := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoB))
	bucket := filepath.Join(physical, "evener", "projects", projectB.ID)
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The parent names project B, so it is the evidence that must answer.
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	parent.EnvInfo.WorkingDir = repoB
	if err := schema.SaveSessionMeta(bucket, parent); err != nil {
		t.Fatal(err)
	}

	// The lane survives with no .git entry. The recorded working directory is a
	// subdirectory of it that was deleted, reached through the symlinked home so
	// the recorded spelling is the link's.
	//
	// The lane is written where a managed lane actually goes,
	// <bucket>/worktrees/<projectID>/<lane>, so the recorded path's lane root is a
	// directory that exists. A lane directory built without the project segment
	// would make the lane root nonexistent, and a walk from a path with no
	// existing ancestor inside the state tree proves nothing about containment.
	laneDir := filepath.Join(bucket, "worktrees", projectB.ID, "dlg_escaped")
	if err := os.MkdirAll(laneDir, 0o755); err != nil {
		t.Fatalf("mkdir lane: %v", err)
	}
	recorded := filepath.Join(linkedHome, "evener", "projects", projectB.ID, "worktrees", projectB.ID, "dlg_escaped", "pkg")
	row := schema.SessionMeta{ParentSessionID: parent.ID}
	row.EnvInfo.WorkingDir = recorded
	if got, want := projectName(row, bucket), "repo-b"; got != want {
		t.Fatalf("projectName(row recording a deleted subdirectory of a surviving lane through a symlinked state home) = %q, want its parent's %q (not the checkout enclosing the state dir)", got, want)
	}
}

// TestFind_ProjectName_MissingSubdirOfSymlinkedLiveLaneResolvesPointer is the
// other half of the containment rule, and it is what keeps refusal from being the
// only answer. The lane root is LIVE — it still holds a linked-worktree .git
// pointer naming its main checkout — and the recorded directory is a subdirectory
// of it that has been deleted, spelled through the symlinked state home.
//
// Refusing the walk whenever the two spellings disagree would lose this: the
// lane's own pointer is what identifies the project, and it is reachable. The
// prefix of each path has to be resolved consistently so containment holds and
// the walk still reaches the pointer. Answering the parent's label instead would
// pass a containment-only check by luck of the fixture, so the two labels are
// made to differ.
func TestFind_ProjectName_MissingSubdirOfSymlinkedLiveLaneResolvesPointer(t *testing.T) {
	mainCheckout, liveLane := gittest.NewLinkedWorktree(t)

	physical := t.TempDir()
	linkedHome := filepath.Join(t.TempDir(), "state-home-link")
	if err := os.Symlink(physical, linkedHome); err != nil {
		t.Fatalf("symlink state home: %v", err)
	}
	t.Setenv("XDG_STATE_HOME", linkedHome)

	projectB := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(mainCheckout))
	bucket := filepath.Join(physical, "evener", "projects", projectB.ID)
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "worktrees", projectB.ID), 0o755); err != nil {
		t.Fatalf("mkdir lane parent: %v", err)
	}

	// The lane root is the live linked worktree, so its .git pointer is what the
	// bounded walk has to reach.
	laneDir := filepath.Join(bucket, "worktrees", projectB.ID, "dlg_live")
	if err := os.Symlink(liveLane, laneDir); err != nil {
		t.Fatalf("symlink live lane into the bucket: %v", err)
	}

	// A parent names a DIFFERENT repository, so a walk that gives up and asks the
	// parent is visible in the result.
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/parent-decoy-repo.git"
	parent.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "gone-parent-checkout")
	if err := schema.SaveSessionMeta(bucket, parent); err != nil {
		t.Fatal(err)
	}

	recorded := filepath.Join(linkedHome, "evener", "projects", projectB.ID, "worktrees", projectB.ID, "dlg_live", "pkg")
	row := schema.SessionMeta{ParentSessionID: parent.ID}
	row.EnvInfo.WorkingDir = recorded
	if got, want := projectName(row, bucket), filepath.Base(mainCheckout); got != want {
		t.Fatalf("projectName(deleted subdir of a live lane through a symlinked state home) = %q, want the lane's own main checkout %q (not the parent's %q)", got, want, "parent-decoy-repo")
	}
}

// TestFind_ProjectName_MissingSiblingCheckoutProvesNothing covers a sibling whose
// checkout was nested inside a different repository and has since been removed.
// Walking from the missing path finds the enclosing repository's .git, so the
// deleted directory inherits an identity it never had — and a deleted managed lane
// then rejects that sibling's saved origin as conflicting evidence, losing the
// only label it had.
//
// Absence of a path proves nothing about its project. The saved origin must stay
// eligible, and the project ID recorded in the lane's own path must not be
// weakened.
func TestFind_ProjectName_MissingSiblingCheckoutProvesNothing(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	// The enclosing repository, whose .git is what an unbounded walk from the
	// missing path would find.
	enclosing := newNamedCheckout(t, "enclosing-repo")

	// The lane's repository, and a bucket for it.
	laneRepo := newNamedCheckout(t, "lane-repo")
	laneProject := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(laneRepo))
	bucket, err := bucketDirForProject(stateHome, laneProject)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The sibling's checkout lived inside the enclosing repository and is now
	// gone. Its saved origin is the only surviving record of the lane's project.
	goneCheckout := filepath.Join(enclosing, "vendor", "lane-repo-copy")
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/lane-repo.git"
	sibling.EnvInfo.WorkingDir = goneCheckout
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// The row is a deleted managed lane for the lane's project, with no owner and
	// no parent, so the sibling's saved origin is the only thing that can name it.
	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", laneProject.ID, "dlg_missing_sibling")
	if got, want := projectName(lane, bucket), "lane-repo"; got != want {
		t.Fatalf("projectName(lane whose only sibling's checkout was removed from inside another repo) = %q, want the sibling's saved origin %q", got, want)
	}

	// The project ID recorded in a DELETED managed lane is still its own answer,
	// which is the property the existence check must not touch.
	deletedLane := schema.SessionMeta{}
	deletedLane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", laneProject.ID, "dlg_records_its_project")
	if got, want := projectName(deletedLane, bucket), "lane-repo"; got != want {
		t.Fatalf("projectName(deleted managed lane recording its project) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_OwnerRestoreSymlinkAliasIsStillALane covers an owner whose
// restore root is a symlink to a surviving state lane. The structural lookup
// resolves the alias, recognizes the lane, and answers "no project" — its leaf is
// a lane name. Classifying the alias instead of the resolved path sends the alias
// down the ordinary-directory branch, where its basename is offered as a project
// name ahead of the parent that can still name the repository.
func TestFind_ProjectName_OwnerRestoreSymlinkAliasIsStillALane(t *testing.T) {
	// The bucket is the canonical spelling, which is what session construction
	// records. The lane below is built under the same spelling and the alias
	// resolves to it physically, so a fixture that kept the lexical spelling here
	// would compare a physical lane path against a lexical bucket and label the
	// row from the alias — on any host, because the link is made here.
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	// A surviving lane directory with no usable Git metadata: nothing in it, or
	// above it below the lane root, identifies a checkout.
	liveLane := filepath.Join(stateDir, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_restore")
	if err := os.MkdirAll(liveLane, 0o755); err != nil {
		t.Fatalf("mkdir live lane: %v", err)
	}
	// The alias the owner recorded: a symlink to the lane, not a directory of its
	// own, and its own name says nothing about a repository.
	alias := filepath.Join(t.TempDir(), "not-a-repo-name")
	if err := os.Symlink(liveLane, alias); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}

	ownerID := identifier.MustNewSessionID()
	owner := schema.SessionMeta{ID: ownerID}
	owner.WorktreePath = alias
	owner.WorktreeRestoreRoot = alias
	if err := schema.SaveSessionMeta(stateDir, owner); err != nil {
		t.Fatal(err)
	}

	// The parent is the checkout the lane was created from, and its saved origin
	// is the only record that names the project.
	repo := newNamedCheckout(t, "repo-b")
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	parent.EnvInfo.WorkingDir = repo
	if err := schema.SaveSessionMeta(stateDir, parent); err != nil {
		t.Fatal(err)
	}

	row := schema.SessionMeta{ParentSessionID: parent.ID}
	row.EnvInfo.WorkingDir = filepath.Join(stateDir, "sessions", ownerID, "worktrees", "dlg_row")
	if got, want := projectName(row, stateDir), "repo-b"; got != want {
		t.Fatalf("projectName(lane whose owner recorded a symlink to a state lane) = %q, want the parent's %q", got, want)
	}
}

// TestFind_ProjectName_OwnerHomeSymlinkAliasIsStillALane covers the owner's
// HOME fallback, which is the same question as the restore-root branch asked
// about a different field. An owner that never entered a worktree records no
// restore root, so HomeDir answers with its working directory — here an alias to
// a state lane. Classified by the alias it is an ordinary directory and its leaf
// outranks the parent; classified from the structural lookup it is a lane and
// contributes nothing.
func TestFind_ProjectName_OwnerHomeSymlinkAliasIsStillALane(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	liveLane := filepath.Join(stateDir, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_home")
	if err := os.MkdirAll(liveLane, 0o755); err != nil {
		t.Fatalf("mkdir live lane: %v", err)
	}
	alias := filepath.Join(t.TempDir(), "not-a-repo-name")
	if err := os.Symlink(liveLane, alias); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}

	// The owner records no restore root: HomeDir answers with WorkingDir.
	ownerID := identifier.MustNewSessionID()
	owner := schema.SessionMeta{ID: ownerID}
	owner.EnvInfo.WorkingDir = alias
	if err := schema.SaveSessionMeta(stateDir, owner); err != nil {
		t.Fatal(err)
	}

	repo := newNamedCheckout(t, "repo-b")
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	parent.EnvInfo.WorkingDir = repo
	if err := schema.SaveSessionMeta(stateDir, parent); err != nil {
		t.Fatal(err)
	}

	row := schema.SessionMeta{ParentSessionID: parent.ID}
	row.EnvInfo.WorkingDir = filepath.Join(stateDir, "sessions", ownerID, "worktrees", "dlg_home_row")
	if got, want := projectName(row, stateDir), "repo-b"; got != want {
		t.Fatalf("projectName(lane whose owner's home directory is a symlink to a state lane) = %q, want the parent's %q", got, want)
	}

	// An ordinary home directory keeps its basename: only a lane is excluded.
	// Without this, "no evidence" and "no fallback" would be the same code and the
	// exclusion above would be indistinguishable from having deleted the branch.
	plain := filepath.Join(t.TempDir(), "plain-workspace")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatalf("mkdir plain home: %v", err)
	}
	plainOwner := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	plainOwner.EnvInfo.WorkingDir = plain
	if err := schema.SaveSessionMeta(stateDir, plainOwner); err != nil {
		t.Fatal(err)
	}
	plainRow := schema.SessionMeta{}
	plainRow.EnvInfo.WorkingDir = filepath.Join(stateDir, "sessions", plainOwner.ID, "worktrees", "dlg_plain_row")
	if got, want := projectName(plainRow, stateDir), "plain-workspace"; got != want {
		t.Fatalf("projectName(lane whose owner's home is an ordinary directory) = %q, want the recorded basename %q", got, want)
	}
}

// TestFind_ProjectName_SiblingRestoreSymlinkAliasIsStillALane covers the same
// alias classification on the sibling scan. A sibling's restore root is a symlink
// to a surviving state lane, so the resolved path is a lane that names no
// project; the alias, read as an ordinary directory, would offer its own leaf as
// a candidate instead. The ordinary-directory half of this fallback is pinned by
// TestFind_ProjectName_SiblingRestoreRootBasenameFallback.
func TestFind_ProjectName_SiblingRestoreSymlinkAliasIsStillALane(t *testing.T) {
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

	liveLane := filepath.Join(bucket, "sessions", identifier.MustNewSessionID(), "worktrees", "dlg_restore")
	if err := os.MkdirAll(liveLane, 0o755); err != nil {
		t.Fatalf("mkdir live lane: %v", err)
	}
	alias := filepath.Join(t.TempDir(), "not-a-repo-name")
	if err := os.Symlink(liveLane, alias); err != nil {
		t.Fatalf("symlink alias: %v", err)
	}

	// The sibling's only surviving record is that alias. It names no project, so
	// it must not answer for the lane.
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.WorktreeRestoreRoot = alias
	sibling.EnvInfo.WorkingDir = alias
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	lane := schema.SessionMeta{}
	lane.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectA.ID, "dlg_alias_only")
	if got := projectName(lane, bucket); got != "" {
		t.Fatalf("projectName(lane whose only sibling recorded a symlink to a state lane) = %q, want empty (a lane leaf is not a project)", got)
	}
}

// TestFind_ProjectName_RestoreRootDoesNotMaskTheWorkingDir covers a parent that
// entered a managed worktree before the working directory was recorded absolute.
// Its restore root is a relative ".", which names no checkout; its working
// directory is still the absolute checkout the lane was created from. A record
// consulted through one preferred field answers with nothing and takes the
// still-valid field down with it, so the deleted lane loses its only label.
//
// Not parallel: the relative restore root is what this case is about.
func TestFind_ProjectName_RestoreRootDoesNotMaskTheWorkingDir(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	checkout := newNamedCheckout(t, "masked-repo")
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.WorktreeRestoreRoot = "."
	parent.EnvInfo.WorkingDir = checkout
	if err := schema.SaveSessionMeta(stateDir, parent); err != nil {
		t.Fatal(err)
	}

	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(checkout))
	row := schema.SessionMeta{ParentSessionID: parent.ID}
	row.EnvInfo.WorkingDir = filepath.Join(stateDir, "worktrees", project.ID, "dlg_masked")
	if got, want := projectName(row, stateDir), filepath.Base(checkout); got != want {
		t.Fatalf("projectName(deleted lane whose parent recorded a relative restore root and an absolute working dir) = %q, want the working directory's %q", got, want)
	}
}

// TestFind_ProjectName_SiblingRestoreRootDoesNotMaskItsLane covers the same
// masking in the direction that mislabels rather than omits. A sibling in a
// legacy-named bucket — the one shape where sibling inference is still allowed
// without a project to check against — records a restore root that has
// disappeared AND the managed lane path it occupied, which records its project.
// Reading only the restore root makes the sibling look like an unrelated
// directory and lends its saved origin to the row; reading the lane path first
// makes it evidence for its own project and nothing for a different one.
func TestFind_ProjectName_SiblingRestoreRootDoesNotMaskItsLane(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	// A legacy bucket: the layout ancestor exists but the basename is not a
	// project ID, so the bucket records no project of its own.
	bucket := filepath.Join(stateHome, "evener", "projects", "legacy-bucket")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	repoB := newNamedCheckout(t, "repo-b")
	projectB := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoB))
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.WorktreeRestoreRoot = filepath.Join(t.TempDir(), "gone-restore")
	sibling.WorktreePath = filepath.Join(bucket, "worktrees", projectB.ID, "dlg_sibling_lane")
	sibling.EnvInfo.WorkingDir = sibling.WorktreePath
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/repo-b.git"
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// The row is a managed lane of a DIFFERENT project. B's origin must not label
	// it, and the sibling's lane path is what makes that provable.
	repoA := newNamedCheckout(t, "repo-a")
	projectA := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(repoA))
	if projectA.ID == projectB.ID {
		t.Fatalf("fixture projects collided at %q", projectA.ID)
	}
	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", projectA.ID, "dlg_other")
	if got := projectName(row, bucket); got != "" {
		t.Fatalf("projectName(lane of repo A beside a sibling whose restore root is gone and whose lane records repo B) = %q, want empty", got)
	}
}

// TestFind_ProjectName_DanglingWorkdirAliasUsesSavedLanePath covers the row
// itself having been launched through a symlink to its managed lane: the symlink
// is recorded as the working directory and the lane itself as the worktree path.
// Once the lane is removed the alias dangles, so a walk that starts from the
// alias climbs to whatever encloses it — here a checkout that is not the lane's
// project at all, and the exit is the alias basename. The lane path the record
// still carries is the identity, and it is what the row must be labelled from.
func TestFind_ProjectName_DanglingWorkdirAliasUsesSavedLanePath(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	// The alias sits inside an unrelated checkout, so an unbounded walk from it
	// names that checkout rather than nothing.
	unrelated := newNamedCheckout(t, "unrelated-repo")
	alias := filepath.Join(unrelated, "lane-alias")
	if err := os.Symlink(filepath.Join(stateDir, "worktrees", "gone-project-0123456789", "dlg_alias"), alias); err != nil {
		t.Fatalf("symlink dangling alias: %v", err)
	}

	// The row records both: the alias as its working directory and the lane
	// itself as its saved worktree path. Its project is the one the lane path
	// records, whose checkout is gone.
	row := schema.SessionMeta{}
	row.WorktreePath = filepath.Join(stateDir, "worktrees", "gone-project-0123456789", "dlg_alias")
	row.EnvInfo.WorkingDir = alias
	if got := projectName(row, stateDir); got != "" {
		t.Fatalf("projectName(row whose dangling workdir alias sits inside %q and whose saved lane path records another project) = %q, want empty", "unrelated-repo", got)
	}
}

// TestFind_ProjectName_DeletedLaneUsesSurvivingRestoreRoot covers the originless
// root session of a flat state dir after its managed worktree is pruned while
// the original checkout is still there. The record keeps both the lane it
// occupied and the root it entered from; the lane field is tried first, and
// answering "" from it would discard a restore root that still names the
// project. A missing lane is no evidence, so the surviving root answers.
func TestFind_ProjectName_DeletedLaneUsesSurvivingRestoreRoot(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	checkout := newNamedCheckout(t, "surviving-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(checkout))

	// The lane is gone; the checkout it was cut from is not.
	row := schema.SessionMeta{}
	row.WorktreePath = filepath.Join(stateDir, "worktrees", project.ID, "dlg_pruned")
	row.WorktreeRestoreRoot = checkout
	row.EnvInfo.WorkingDir = row.WorktreePath
	if got, want := projectName(row, stateDir), "surviving-repo"; got != want {
		t.Fatalf("projectName(originless row whose lane was pruned and whose restore root still exists) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_PrunedLaneFallsBackToMovedRestoreRoot covers the case the
// surviving-restore-root rule misses: the checkout MOVED as well, so nothing on
// disk resolves. The record still holds an absolute restore root, and that path
// hashes to the same project ID the pruned lane's own path carries, so the
// recording identifies the lane's project without anything being walked.
//
// Landing on the empty lane fallback throws that away. The lane's own leaf is
// still kept out of the result: a lane name is not a repository name, and only
// the restore root supplies one.
func TestFind_ProjectName_PrunedLaneFallsBackToMovedRestoreRoot(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	// The checkout is gone, and its recorded path is what the lane was cut under.
	// The path is canonical from the start, because the ID the lane's own path
	// records was computed from the canonical form: on a host whose temp prefix is
	// a symlink the lexical spelling hashes to a different ID.
	moved := filepath.Join(testfs.CanonicalTempDir(t), "moved-away-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(moved))

	row := schema.SessionMeta{}
	row.WorktreePath = filepath.Join(stateDir, "worktrees", project.ID, "dlg_pruned_moved")
	row.WorktreeRestoreRoot = moved
	row.EnvInfo.WorkingDir = row.WorktreePath
	if got, want := projectName(row, stateDir), "moved-away-repo"; got != want {
		t.Fatalf("projectName(pruned lane whose saved restore root moved but still hashes to the lane's project) = %q, want the restore root's basename %q, not the lane leaf", got, want)
	}
}

// TestFind_ProjectName_PrunedLaneKeepsNoLeafWhenProjectIsUnrecorded is the
// negative half of the rule above: the restore-root basename is licensed by the
// restore root identifying the LANE'S project. An ownerless lane at
// <stateDir>/worktrees/<lane> records no project of its own, so no restore root
// can be shown to identify anything, and the label stays empty. Answering the
// lane's leaf here is the phantom project name the guard exists to prevent.
func TestFind_ProjectName_PrunedLaneKeepsNoLeafWhenProjectIsUnrecorded(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	moved := filepath.Join(t.TempDir(), "unverified-moved-repo")
	row := schema.SessionMeta{}
	// An ownerless lane: <stateDir>/worktrees/<lane>, with no project segment.
	row.WorktreePath = filepath.Join(stateDir, "worktrees", "dlg_no_project_segment")
	row.WorktreeRestoreRoot = moved
	row.EnvInfo.WorkingDir = row.WorktreePath
	if got := projectName(row, stateDir); got != "" {
		t.Fatalf("projectName(pruned ownerless lane whose restore root cannot be tied to a recorded project) = %q, want empty, never the lane leaf", got)
	}
}

// TestFind_ProjectName_MatchingRestoreRootDoesNotResolveSiblings covers a pruned
// managed lane whose own record already identifies its project: the recorded
// restore root hashes to the project ID the lane's path carries. The bucket also
// holds a sibling whose checkout is live, so resolving that sibling is work that
// succeeds and leaves a trace.
//
// The label is the same whether or not the sibling is resolved, because the
// row's own record wins. What differs is the work, and on an unavailable mount
// that work blocks the whole read-only search: the bucket-wide scan must not run
// for a row whose own record has already answered. pathResolutions is the
// evidence, since the answer cannot tell the two orders apart.
func TestFind_ProjectName_MatchingRestoreRootDoesNotResolveSiblings(t *testing.T) {
	stateHome := transcripttest.PinStateHome(t)

	// The lane's own restore root, gone but recorded. It is canonical from the
	// start, because the lane's path records the canonical hash.
	own := filepath.Join(testfs.CanonicalTempDir(t), "own-record-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(own))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The sibling's checkout is LIVE and names a DIFFERENT project, so it can
	// never be this lane's label: only the work of asking it is under test.
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.WorkingDir = newNamedCheckout(t, "sibling-live-checkout")
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	resolver := newProjectNameResolver()
	row := schema.SessionMeta{}
	row.WorktreePath = filepath.Join(bucket, "worktrees", project.ID, "dlg_pruned")
	row.WorktreeRestoreRoot = own
	row.EnvInfo.WorkingDir = row.WorktreePath
	if got, want := resolver.projectName(row, bucket), "own-record-repo"; got != want {
		t.Fatalf("projectName(pruned lane whose recorded restore root matches its project) = %q, want its own record's %q", got, want)
	}
	if resolver.pathResolutions != 0 {
		t.Fatalf("the lookup resolved %d recorded path(s) although the row's own record already named its project; a checkout on an unavailable mount would hold the whole search", resolver.pathResolutions)
	}
}

// TestFind_ProjectName_OwnerLabelDoesNotWalkTheParentCheckout covers a pruned
// session-owned lane whose owner's restore root still resolves. The owner is the
// row's own record and outranks a parent, so the label is settled before the
// parent is read — and reading the parent resolves its recorded paths, a
// filesystem call that an unavailable mount stalls.
//
// Both records point at live checkouts, so every resolution succeeds and leaves
// a trace. Only the owner's one resolution is needed: a lookup that also read
// the parent's record cannot stop at one.
func TestFind_ProjectName_OwnerLabelDoesNotWalkTheParentCheckout(t *testing.T) {
	bucket := transcripttest.NewConfiguredBucket(t)

	// The owner's restore root is live, so reading the owner's record resolves
	// exactly one path and produces the label.
	ownerRestore := filepath.Join(t.TempDir(), "owner-restore-repo")
	if err := os.MkdirAll(ownerRestore, 0o755); err != nil {
		t.Fatalf("mkdir owner restore: %v", err)
	}
	ownerID := identifier.MustNewSessionID()
	owner := schema.SessionMeta{ID: ownerID, WorktreeRestoreRoot: ownerRestore}
	owner.EnvInfo.WorkingDir = ownerRestore
	if err := schema.SaveSessionMeta(bucket, owner); err != nil {
		t.Fatal(err)
	}

	// The parent's checkout is live as well, so a lookup that consults it is
	// visible in the resolution count rather than merely slower.
	parentID := identifier.MustNewSessionID()
	parent := schema.SessionMeta{ID: parentID}
	parent.EnvInfo.WorkingDir = newNamedCheckout(t, "parent-live-checkout")
	if err := schema.SaveSessionMeta(bucket, parent); err != nil {
		t.Fatal(err)
	}

	resolver := newProjectNameResolver()
	row := schema.SessionMeta{ParentSessionID: parentID}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "sessions", ownerID, "worktrees", "dlg_pruned")
	if got, want := resolver.projectName(row, bucket), "owner-restore-repo"; got != want {
		t.Fatalf("projectName(pruned lane whose owner restore root resolves) = %q, want the owner's %q", got, want)
	}
	if resolver.pathResolutions != 1 {
		t.Fatalf("the lookup resolved %d recorded paths; the owner's restore root needs exactly one, and the parent's live checkout is a second walk an unavailable mount stalls", resolver.pathResolutions)
	}
}

// TestFind_ProjectName_SurvivingWorktreeDirectoryKeepsTheRepoName covers an
// in-repository worktree whose Git metadata is gone twice over: the worktree's
// own .git pointer is removed, and so is the enclosing repository's .git.
//
// The directory itself survives. Nothing above it is a checkout any more, so a
// Git walk finds no root and the surviving directory becomes an ordinary project
// — and its basename is then a LANE name, not the repository the lane was cut
// from. The path still spells the repository's own worktree layout, which is the
// only evidence left, and it names the repository.
//
// The whole shape is constructed here — real directories, real .git entries,
// removed at known points — rather than borrowed from the host, so it proves the
// same thing wherever it runs.
func TestFind_ProjectName_SurvivingWorktreeDirectoryKeepsTheRepoName(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	// A repository with a real worktree under its own .worktrees layout, so both
	// the linked-worktree pointer and the enclosing .git directory are real Git
	// metadata and removing them is a real loss rather than a fixture assumption.
	base := t.TempDir()
	repo := filepath.Join(base, "surviving-repo")
	gittest.Run(t, base, "init", "-q", "surviving-repo")
	gittest.Run(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	lane := filepath.Join(repo, ".worktrees", "lane")
	gittest.Run(t, repo, "worktree", "add", "-q", lane, "-b", "lane-branch")

	if err := os.Remove(filepath.Join(lane, ".git")); err != nil {
		t.Fatalf("remove the worktree's Git pointer: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(repo, ".git")); err != nil {
		t.Fatalf("remove the enclosing repository's Git metadata: %v", err)
	}

	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = lane
	if got, want := projectName(row, stateDir), "surviving-repo"; got != want {
		t.Fatalf("projectName(worktree directory that outlived both its own and its repository's Git metadata) = %q, want the repository name %q, not the lane's own basename %q", got, want, filepath.Base(lane))
	}
}

// TestFind_ProjectName_SiblingRestoreRootLabelsTheProjectItsLaneRecords covers a
// sibling that keeps BOTH records: the pruned managed-lane path it ran in and the
// absolute root that lane was cut from. Both have moved.
//
// The lane path is where the project ID comes from — a managed lane's path
// records it — and the restore root is a separate field that can still display a
// name. When the root's canonical path hashes to that same ID, the two records
// agree about which project the sibling belonged to, and their agreement is
// exactly the claim this candidate makes.
//
// Discarding the root because the lane path was read first drops that claim, and
// an originless lane in the same bucket whose only evidence is this sibling then
// loses its label. The lane's own leaf stays suppressed: it is a lane name.
func TestFind_ProjectName_SiblingRestoreRootLabelsTheProjectItsLaneRecords(t *testing.T) {
	stateHome := transcripttest.PinStateHome(t)

	// The sibling's restore root is gone, and its canonical path is the project the
	// sibling's lane path records. The path is canonical from the start for the
	// reason above.
	root := filepath.Join(testfs.CanonicalTempDir(t), "sibling-restore-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(root))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The sibling records no origin. Its pruned lane path carries the project ID,
	// and its separate restore root is the repository root it was cut from.
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.WorktreePath = filepath.Join(bucket, "worktrees", project.ID, "dlg_sibling_lane")
	sibling.WorktreeRestoreRoot = root
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// Another originless lane: its own path records no project, it is gone, and it
	// has no owner or parent. The sibling is the only evidence in the bucket.
	row := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", "dlg_no_project")
	if got, want := projectName(row, bucket), "sibling-restore-repo"; got != want {
		t.Fatalf("projectName(originless lane whose only evidence is a sibling's matching restore root) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_MatchingRestoreRootBeatsAnUnverifiedSibling covers a
// pruned managed lane whose OWN record identifies its project while a bucket
// sibling offers only an unverified origin.
//
// The lane's restore root is gone but recorded, and that path hashes to the
// project ID the lane's own path carries: the row has positively identified its
// project. The sibling saved a different repository's origin and its record
// establishes no project at all, so the sibling's label is bucket-wide inference
// with no project ID — admissible in a project bucket, because there the bucket's
// verified scope is what ties its sessions to one repository, but never a claim
// about THIS lane.
//
// A claim about the lane outranks an inference about its bucket. Answering the
// origin replaces a label the row can prove with one it merely inherits, and the
// result then depends on whether some other session ever used that bucket. The
// origin stays the answer when the lane's own record names nothing, which is what
// keeps an origin-only bucket labelling its pruned lanes.
func TestFind_ProjectName_MatchingRestoreRootBeatsAnUnverifiedSibling(t *testing.T) {
	stateHome := transcripttest.PinStateHome(t)

	// The lane's own restore root, gone but recorded. The bucket is the project
	// bucket for that same ID, so the lane's path and its restore root agree, and
	// the bucket's verified scope makes its sessions one repository.
	moved := filepath.Join(testfs.CanonicalTempDir(t), "own-moved-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(moved))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// An unrelated session that saved another repository's origin and nothing that
	// identifies a project: its recorded directory is gone, so reading its record
	// yields no ID and the candidate is bucket-wide inference only.
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:other/other-repo.git"
	sibling.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "sibling-gone-checkout")
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// A managed lane: its path records its project, and it is gone from disk.
	row := schema.SessionMeta{}
	row.WorktreePath = filepath.Join(bucket, "worktrees", project.ID, "dlg_own_record")
	row.WorktreeRestoreRoot = moved
	row.EnvInfo.WorkingDir = row.WorktreePath
	if got, want := projectName(row, bucket), "own-moved-repo"; got != want {
		t.Fatalf("projectName(pruned lane whose restore root matches its recorded project, beside a sibling's unverified origin) = %q, want its own record's %q", got, want)
	}
}

// TestFind_ProjectName_DeletedNestedCheckoutIsNotItsEnclosingRepo covers an
// originless ordinary checkout nested inside another repository, deleted, so
// only its recorded path survives. A Git walk from the missing directory climbs
// to the enclosing repository's .git and labels the row with it — an
// affiliation the deleted checkout never had. The directory does not exist, so
// its ancestry is not evidence; the recorded basename is.
func TestFind_ProjectName_DeletedNestedCheckoutIsNotItsEnclosingRepo(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	enclosing := newNamedCheckout(t, "enclosing-repo")
	gone := filepath.Join(enclosing, "pkg", "nested-checkout")

	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = gone
	if got, want := projectName(row, stateDir), "nested-checkout"; got != want {
		t.Fatalf("projectName(originless row whose nested checkout was deleted from inside %q) = %q, want the recorded basename %q", "enclosing-repo", got, want)
	}
}

// TestFind_ProjectName_LaneThroughSymlinkedStateHomeKeepsBucketEvidence covers a
// historical lane recorded through a symlinked XDG_STATE_HOME. Discovery works
// from the physical bucket path; the record keeps the link's spelling. The lane
// is deleted, so resolving the full lane path fails and the alias survives, and
// comparing the two spellings as strings makes the lane read as foreign to its
// own bucket — owner and sibling evidence are discarded even though both name
// the same directory. The existing prefixes are what has to be compared.
func TestFind_ProjectName_LaneThroughSymlinkedStateHomeKeepsBucketEvidence(t *testing.T) {
	physical := t.TempDir()
	linkParent := t.TempDir()
	linkedHome := filepath.Join(linkParent, "state-home-link")
	if err := os.Symlink(physical, linkedHome); err != nil {
		t.Fatalf("symlink state home: %v", err)
	}
	t.Setenv("XDG_STATE_HOME", linkedHome)

	bucket := filepath.Join(physical, "evener", "projects", "linked-lane-bucket")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:owner/linked-lane-repo.git"
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatal(err)
	}

	// The row records the lane through the link; discovery opens the physical
	// bucket. The lane directory does not exist, so only the spelling differs.
	aliasBucket := filepath.Join(linkedHome, "evener", "projects", "linked-lane-bucket")
	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = filepath.Join(aliasBucket, "worktrees", "dlg_linked_lane")
	if got, want := projectName(row, bucket), "linked-lane-repo"; got != want {
		t.Fatalf("projectName(deleted lane recorded through a symlinked state home) = %q, want the sibling's %q", got, want)
	}
}

// TestFind_ProjectName_RecordedProjectOutranksForeignOrigin covers a managed
// lane whose path records its project while one sibling names a different
// repository by origin and another positively names the lane's project. The
// origin sibling is admissible — it is unknown-project evidence inside the
// bucket — but it is an inference where the other is a verification, and
// letting the tie fall to whichever row came first labels the lane with
// another repository. A verified identifier outranks an inference.
func TestFind_ProjectName_RecordedProjectOutranksForeignOrigin(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	laneRepo := newNamedCheckout(t, "verified-repo")
	laneProject := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(laneRepo))
	bucket, err := bucketDirForProject(stateHome, laneProject)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The intruder is presented FIRST, which is the order that lets a tie answer
	// with the wrong repository.
	intruder := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	intruder.EnvInfo.GitOriginURL = "git@github.com:owner/intruder-repo.git"
	intruder.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "deleted-intruder")

	// This sibling positively identifies the lane's project: it sits in the
	// checkout the lane was cut from, so its resolved working directory carries
	// that project's ID as well as the origin that names it.
	verified := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	verified.EnvInfo.GitOriginURL = "git@github.com:owner/verified-repo.git"
	verified.EnvInfo.WorkingDir = laneRepo

	resolver := newProjectNameResolver(map[string][]schema.SessionMeta{
		bucket: {intruder, verified},
	})
	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", laneProject.ID, "dlg_ranked")
	if got, want := resolver.projectName(row, bucket), "verified-repo"; got != want {
		t.Fatalf("projectName(managed lane whose recorded project is named by one sibling while another sibling's origin names a different repo) = %q, want the verified %q", got, want)
	}

	// The negative direction: with no sibling naming the lane's project, the
	// origin-only inference must still answer.
	originOnly := newProjectNameResolver(map[string][]schema.SessionMeta{
		bucket: {intruder},
	})
	if got, want := originOnly.projectName(row, bucket), "intruder-repo"; got != want {
		t.Fatalf("projectName(managed lane whose only sibling records an origin) = %q, want the origin-only inference %q", got, want)
	}
}

// TestFind_ProjectName_MatchingSiblingOutranksForeignOrigin covers a managed
// lane whose bucket was reached by another repository through --state-dir. A
// sibling from that other repository records an origin but no project, so it is
// unknown-project evidence; another sibling resolves to the lane's own live
// checkout. Ranking by source alone lets the unverified origin win, because its
// rank is stronger than a resolved checkout — and the lane takes another
// repository's name even though its own checkout is still on disk.
func TestFind_ProjectName_MatchingSiblingOutranksForeignOrigin(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	laneRepo := newNamedCheckout(t, "own-checkout-repo")
	laneProject := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(laneRepo))
	bucket, err := bucketDirForProject(stateHome, laneProject)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The intruder's origin is recorded and its checkout is gone, which is the
	// shape that makes its rank the strongest a sibling can reach.
	intruder := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	intruder.EnvInfo.GitOriginURL = "git@github.com:owner/intruder-repo.git"
	intruder.EnvInfo.WorkingDir = filepath.Join(t.TempDir(), "deleted-intruder")

	// The lane's own checkout, still live. It names the lane's project by
	// resolving to it, which is a positive identification rather than an origin
	// recorded in a bucket that stopped belonging to this repository.
	own := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	own.EnvInfo.WorkingDir = laneRepo

	resolver := newProjectNameResolver(map[string][]schema.SessionMeta{
		bucket: {intruder, own},
	})
	row := schema.SessionMeta{}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", laneProject.ID, "dlg_matching_sibling")
	if got, want := resolver.projectName(row, bucket), "own-checkout-repo"; got != want {
		t.Fatalf("projectName(lane whose own checkout sibling resolves while another sibling's origin names a different repo) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_MovedCheckoutKeepsItsRecordedProject covers an originless
// repository moved away from its recorded path, and its delegate lane pruned, so
// the only surviving record of the repository is an absolute path that no longer
// exists. Hashing that path yields the project ID the lane's own path stores, so
// the recording still proves which project the lane served. Discarding it for
// want of a directory loses a label the basename fallback used to supply.
func TestFind_ProjectName_MovedCheckoutKeepsItsRecordedProject(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	// The recorded path is what the lane was created under; it no longer exists.
	// It is canonical from the start, because the lane's recorded project ID was
	// computed from the canonical form.
	moved := filepath.Join(testfs.CanonicalTempDir(t), "moved-repo")
	movedProject := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(moved))
	bucket, err := bucketDirForProject(stateHome, movedProject)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// The parent is the only row left, and all it keeps is the moved checkout as
	// its working directory.
	parent := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	parent.EnvInfo.WorkingDir = moved
	if err := schema.SaveSessionMeta(bucket, parent); err != nil {
		t.Fatal(err)
	}

	row := schema.SessionMeta{ParentSessionID: parent.ID}
	row.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", movedProject.ID, "dlg_moved")
	if got, want := projectName(row, bucket), "moved-repo"; got != want {
		t.Fatalf("projectName(pruned lane whose only surviving record is a moved checkout path matching the lane's project) = %q, want %q", got, want)
	}
}

// TestFind_ProjectName_RelativeRecordNeverUsesTheSearchersCheckout covers a
// legacy row that saved --dir . with no origin. The record names no checkout:
// resolving it would answer with whichever repository THIS process runs in. A
// search started from a linked worktree would then label the row with that
// worktree's main checkout, which the session never ran in.
//
// The test runs from a checkout of its own, built here, so the wrong answer is
// distinguishable from the right one: a walk of "." resolves to that checkout and
// returns its directory name, which is a name no fixture in this test carries.
func TestFind_ProjectName_RelativeRecordNeverUsesTheSearchersCheckout(t *testing.T) {
	stateDir := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}

	// The searcher's directory is a real checkout named for this test, so a walk of
	// "." has an answer to give and that answer is visibly not the row's.
	searcher := newNamedCheckout(t, "searchers-own-repo")
	previous, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(searcher); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(previous); err != nil {
			t.Fatalf("restore chdir: %v", err)
		}
	})

	row := schema.SessionMeta{EnvInfo: schema.EnvironmentInfo{WorkingDir: "."}}
	if got := projectName(row, stateDir); got != "" {
		t.Fatalf("projectName(legacy row whose only record is a relative --dir, searched from %q) = %q, want empty", "searchers-own-repo", got)
	}
}

// TestFind_ProjectName_MovedParentCheckoutStillNamesItsLane covers a pruned
// managed lane in a flat --state-dir whose only surviving evidence is its
// parent's record. The parent is originless and its checkout has moved, so
// nothing on disk resolves, but the recorded absolute path hashes to the same
// project ID the lane's own path stores. That recording is evidence even after
// the directory it names is gone: the row's own admissibility decides whether
// the parent names the lane, so a parent from another project is still refused.
//
// Bucket-wide inference is disabled here, which is what makes the parent the
// only source that can answer: a flat override is not a per-project bucket.
func TestFind_ProjectName_MovedParentCheckoutStillNamesItsLane(t *testing.T) {
	moved := newNamedCheckout(t, "moved-repo")
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(moved))
	flat := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(flat, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir flat state dir: %v", err)
	}
	if err := os.RemoveAll(moved); err != nil {
		t.Fatalf("move the parent checkout away: %v", err)
	}

	parentID := identifier.MustNewSessionID()
	parent := schema.SessionMeta{ID: parentID}
	parent.EnvInfo.WorkingDir = moved
	if err := schema.SaveSessionMeta(flat, parent); err != nil {
		t.Fatal(err)
	}

	row := schema.SessionMeta{ParentSessionID: parentID}
	row.EnvInfo.WorkingDir = filepath.Join(flat, "worktrees", project.ID, "dlg_moved_parent")
	if got, want := projectName(row, flat), "moved-repo"; got != want {
		t.Fatalf("projectName(pruned lane whose originless parent checkout moved) = %q, want the parent's recorded project %q", got, want)
	}
}

// TestFind_ProjectName_MovedParentCheckoutThroughSymlinkStillNamesItsLane is the
// same case with the symlink made explicitly, so it covers the same behavior on
// Linux and Darwin.
//
// On macOS /var is a symlink to /private/var, so a temp directory is already
// reached through one and this bug shows up there on its own. A test that only
// fails because the host happens to hide a link is not a proof: it passes on
// Linux whether the code is right or wrong. Building the link here makes the
// case identical on both.
//
// The parent's checkout is removed, so its project ID can only come from
// hashing the recorded path. That recorded path names the checkout through the
// link; the lane was created under the canonical form. Hashing the lexical path
// does not reproduce it, and the label is lost.
func TestFind_ProjectName_MovedParentCheckoutThroughSymlinkStillNamesItsLane(t *testing.T) {
	// A physical directory reached through a link, which is the shape /var has.
	physicalParent := t.TempDir()
	linkedParent := filepath.Join(t.TempDir(), "linked-root")
	if err := os.Symlink(physicalParent, linkedParent); err != nil {
		t.Fatalf("symlink root: %v", err)
	}

	// The checkout is created at its PHYSICAL path, so the ID recorded when the
	// lane was made is the canonical one.
	movedPhysical := filepath.Join(physicalParent, "linked-moved-repo")
	if err := os.MkdirAll(movedPhysical, 0o755); err != nil {
		t.Fatalf("mkdir checkout: %v", err)
	}
	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(movedPhysical))

	flat := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(filepath.Join(flat, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir flat state dir: %v", err)
	}
	if err := os.RemoveAll(movedPhysical); err != nil {
		t.Fatalf("move the parent checkout away: %v", err)
	}

	// The record keeps the spelling the session used: through the link.
	parentID := identifier.MustNewSessionID()
	parent := schema.SessionMeta{ID: parentID}
	parent.EnvInfo.WorkingDir = filepath.Join(linkedParent, "linked-moved-repo")
	if err := schema.SaveSessionMeta(flat, parent); err != nil {
		t.Fatal(err)
	}

	row := schema.SessionMeta{ParentSessionID: parentID}
	row.EnvInfo.WorkingDir = filepath.Join(flat, "worktrees", project.ID, "dlg_linked_parent")
	if got, want := projectName(row, flat), "linked-moved-repo"; got != want {
		t.Fatalf("projectName(pruned lane whose parent checkout moved and was recorded through a symlink) = %q, want %q from the canonical hash", got, want)
	}
}

// TestFind_ProjectName_RelativeFallbacksNeverLabelADot covers the two basename
// fallbacks a legacy record can reach: a sibling's restore root and an owner's
// home directory. Both answer from a recorded path's last segment, which is only
// meaningful for a path that named a directory. A relative record names none —
// it would be read against whatever directory this process happens to run in —
// and "." is a label every such record shares, so neither fallback may produce
// it.
func TestFind_ProjectName_RelativeFallbacksNeverLabelADot(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	project := identifier.ProjectFromCanonicalPath(identifier.ResolveClean(newNamedCheckout(t, "dot-repo")))
	bucket, err := bucketDirForProject(stateHome, project)
	if err != nil {
		t.Fatalf("runtime layout helper: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatalf("mkdir bucket: %v", err)
	}

	// A sibling that records only a relative restore root and no origin.
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.WorktreeRestoreRoot = "."
	sibling.WorktreePath = filepath.Join(bucket, "worktrees", project.ID, "dlg_dot_sibling")

	resolver := newProjectNameResolver(map[string][]schema.SessionMeta{
		bucket: {sibling},
	})
	ownerless := schema.SessionMeta{}
	ownerless.EnvInfo.WorkingDir = filepath.Join(bucket, "worktrees", project.ID, "dlg_dot_lane")
	if got, want := resolver.projectName(ownerless, bucket), ""; got != want {
		t.Fatalf("projectName(ownerless lane whose only sibling records a relative restore root) = %q, want %q", got, want)
	}

	// An owner that records an origin-less relative home directory.
	ownerID := identifier.MustNewSessionID()
	owner := schema.SessionMeta{ID: ownerID}
	owner.EnvInfo.WorkingDir = "."
	if err := schema.SaveSessionMeta(bucket, owner); err != nil {
		t.Fatal(err)
	}
	owned := schema.SessionMeta{}
	owned.EnvInfo.WorkingDir = filepath.Join(bucket, "sessions", ownerID, "worktrees", "dlg_dot_owner")
	if got, want := resolver.projectName(owned, bucket), ""; got != want {
		t.Fatalf("projectName(lane whose owner records a relative home directory) = %q, want %q", got, want)
	}
}
