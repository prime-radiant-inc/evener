package agent

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
)

// These are REAL-git integration tests for the unmanaged-visibility half of
// `list` and for the `adopt` operation (spec §5 list; §6 "Metadata sidecar":
// a worktree without a sidecar inside the managed dir is provenance-unknown
// and is never auto-adopted). Their subject IS git's observable behavior — a
// hand-made `git worktree add` under the managed root, and what evener may then
// do with it — so they run on the real-git harness defined in
// session_tools_worktree_create_test.go / _switch_test.go.

// adoptOp drives the adopt operation through the registered tool surface.
func (r *wtRepo) adoptOp(t *testing.T, args map[string]any) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	full := map[string]any{"operation": "adopt"}
	maps.Copy(full, args)
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), full)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("adopt result is %T, want map[string]any", out)
	}
	return m, nil
}

// addUnmanagedWorktreeFixture places a worktree under the managed root by
// hand — a raw `git worktree add`, no sidecar — which is exactly the stray
// evener must surface but never adopt on its own.
func (r *wtRepo) addUnmanagedWorktreeFixture(t *testing.T, name, branch string) string {
	t.Helper()
	path := r.managedPath(t, r.canonicalMain(t), name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir managed parent: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "add", "-b", branch, path, r.head)
	return path
}

// listUnmanaged extracts the "unmanaged" slice from a list result.
func listUnmanaged(t *testing.T, out map[string]any) []map[string]any {
	t.Helper()
	raw, ok := out["unmanaged"].([]map[string]any)
	if !ok {
		t.Fatalf("unmanaged is %T, want []map[string]any", out["unmanaged"])
	}
	return raw
}

// TestWorktreeList_SurfacesUnmanagedWorktreesInTheirOwnSection covers brief
// step 1(a): a raw `git worktree add` under the managed root is reported in a
// labeled, id-less `unmanaged` section — path and branch only — and never
// mixed into the managed entries, whose names are the ones remove/switch
// accept.
func TestWorktreeList_SurfacesUnmanagedWorktreesInTheirOwnSection(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "managed-lane")
	strayPath := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")

	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	entries := listEntries(t, out)
	if len(entries) != 1 {
		t.Fatalf("managed entries = %d, want 1: %+v", len(entries), entries)
	}
	findEntry(t, entries, "managed-lane")

	unmanaged := listUnmanaged(t, out)
	if len(unmanaged) != 1 {
		t.Fatalf("unmanaged entries = %d, want 1: %+v", len(unmanaged), unmanaged)
	}
	u := unmanaged[0]
	if u["path"] != strayPath {
		t.Errorf("unmanaged path = %v, want %s", u["path"], strayPath)
	}
	if u["branch"] != "stray-lane" {
		t.Errorf("unmanaged branch = %v, want stray-lane", u["branch"])
	}
	if _, ok := u["name"]; ok {
		t.Errorf("unmanaged entry carries a name (%v); it is id-less until adopted", u["name"])
	}

	msg, _ := out["message"].(string)
	if !strings.Contains(msg, "unmanaged") || !strings.Contains(msg, strayPath) {
		t.Errorf("message = %q, want it to label the unmanaged worktree and name its path", msg)
	}
	// The digest's hands-off guarantee is model-facing text a caller acts on, so
	// it is pinned to the two things remove really delivers: sweep never touches
	// an unmanaged worktree, and remove refuses one only without force (step 5
	// gates on !force && !hasSidecar). Pinning the claims, not the sentence,
	// leaves ordinary rewording free but fails if the promise itself changes.
	if !strings.Contains(msg, "never sweeps") {
		t.Errorf("message = %q, want the never-sweeps guarantee", msg)
	}
	if !strings.Contains(msg, "never removes without force") {
		t.Errorf("message = %q, want the removal guarantee stated as force-gated, not absolute", msg)
	}
}

// TestWorktreeAdopt_RoundTripMakesItManaged covers brief step 1(b): adopt by
// path writes the sidecar recording the ADOPTING session as creator, after
// which the worktree appears managed and switch/remove work on it by name
// with no force.
func TestWorktreeAdopt_RoundTripMakesItManaged(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strayPath := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")

	res, err := r.adoptOp(t, map[string]any{"path": strayPath})
	if err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if res["path"] != strayPath {
		t.Errorf("adopt path = %v, want %s", res["path"], strayPath)
	}
	if res["name"] != "stray-lane" || res["branch"] != "stray-lane" {
		t.Errorf("adopt name/branch = %v/%v, want stray-lane/stray-lane", res["name"], res["branch"])
	}

	metaDir := r.metaDir(t, r.canonicalMain(t))
	sc, err := worktree.ReadSidecar(metaDir, "stray-lane")
	if err != nil {
		t.Fatalf("read adopted sidecar: %v", err)
	}
	if sc.CreatorSession != r.s.id {
		t.Errorf("sidecar creator_session = %q, want the adopting session %q", sc.CreatorSession, r.s.id)
	}
	if sc.Name != "stray-lane" || sc.Branch != "stray-lane" {
		t.Errorf("sidecar name/branch = %q/%q, want stray-lane/stray-lane", sc.Name, sc.Branch)
	}
	if sc.OriginalRoot != r.canonicalMain(t) {
		t.Errorf("sidecar original_root = %q, want %q", sc.OriginalRoot, r.canonicalMain(t))
	}
	if sc.CreatedAt == "" {
		t.Error("sidecar created_at is empty")
	}

	// It is managed now: out of the unmanaged section, into the entries.
	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list after adopt: %v", err)
	}
	if u := listUnmanaged(t, out); len(u) != 0 {
		t.Errorf("unmanaged after adopt = %+v, want empty", u)
	}
	e := findEntry(t, listEntries(t, out), "stray-lane")
	if e["has_metadata"] != true {
		t.Errorf("adopted entry has_metadata = %v, want true", e["has_metadata"])
	}

	// switch and remove now work on it by name, with no force.
	if _, err := r.switchOp(t, map[string]any{"name": "stray-lane"}); err != nil {
		t.Fatalf("switch to adopted worktree: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit adopted worktree: %v", err)
	}
	if _, err := r.removeOp(t, map[string]any{"name": "stray-lane"}); err != nil {
		t.Fatalf("remove adopted worktree without force: %v", err)
	}
	if _, statErr := os.Stat(strayPath); !os.IsNotExist(statErr) {
		t.Errorf("adopted worktree still present after remove: %v", statErr)
	}
}

// TestWorktreeAdopt_Refusals drives every state adopt must refuse. Each refusal
// names its own reason and leaves the worktree's provenance as it found it: no
// sidecar appears, and one that already exists is not rewritten.
func TestWorktreeAdopt_Refusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		lane string
		// arrange places the worktree and returns its path.
		arrange func(t *testing.T, r *wtRepo) string
		// want is the refusal's sentinel. The invalid-name row has none: its
		// directory and branch agree, so no later guard could refuse it.
		want error
	}{
		{
			// A registered worktree outside the managed root stays switchable and
			// exitable but never evener's to remove or sweep (spec §4 by-path step
			// 4), and adoption is the only thing that would change that.
			name: "outside the managed root",
			lane: "sibling",
			arrange: func(t *testing.T, r *wtRepo) string {
				return r.addSiblingWorktree(t, "sibling", "sibling-branch")
			},
			want: errWorktreeOutsideManagedRoot,
		},
		{
			// git accepts feat+x as a branch; evener's name rule does not.
			name: "name evener would not create",
			lane: "feat+x",
			arrange: func(t *testing.T, r *wtRepo) string {
				return r.addUnmanagedWorktreeFixture(t, "feat+x", "feat+x")
			},
		},
		{
			name: "detached HEAD",
			lane: "stray-lane",
			arrange: func(t *testing.T, r *wtRepo) string {
				path := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")
				wtGit(t, path, "checkout", "--detach")
				return path
			},
			want: errWorktreeDetachedHead,
		},
		{
			// A managed worktree's directory name IS its branch name: remove and
			// sweep both delete refs/heads/<name>, so adopting a mismatch would aim
			// them at the wrong branch.
			name: "branch differs from the directory name",
			lane: "stray-lane",
			arrange: func(t *testing.T, r *wtRepo) string {
				return r.addUnmanagedWorktreeFixture(t, "stray-lane", "some-other-branch")
			},
			want: errWorktreeBranchNameMismatch,
		},
		{
			// A lock held by someone else is that owner's occupancy (spec §5 lock
			// state machine), refused rather than raced.
			name: "locked by another session",
			lane: "stray-lane",
			arrange: func(t *testing.T, r *wtRepo) string {
				path := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")
				wtGit(t, r.mainRoot, "worktree", "lock", "--reason", "evener:some-other-session", path)
				return path
			},
			want: errWorktreeLockedByAnotherOwner,
		},
		{
			// A second adopt must not relabel an existing lane's creator.
			name: "already managed",
			lane: "lane",
			arrange: func(t *testing.T, r *wtRepo) string {
				return r.createExitedLane(t)
			},
			want: errWorktreeAlreadyManaged,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			path := tc.arrange(t, r)
			metaDir := r.metaDir(t, r.canonicalMain(t))
			before, beforeErr := worktree.ReadSidecar(metaDir, tc.lane)

			_, err := r.adoptOp(t, map[string]any{"path": path})
			if err == nil {
				t.Fatal("adopt accepted the worktree")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("adopt err = %v, want %v", err, tc.want)
			}
			after, afterErr := worktree.ReadSidecar(metaDir, tc.lane)
			if (beforeErr == nil) != (afterErr == nil) || !reflect.DeepEqual(before, after) {
				t.Errorf("refused adopt changed the sidecar: before (%+v, %v), after (%+v, %v)", before, beforeErr, after, afterErr)
			}
		})
	}
}

// TestWorktreeAdopt_NothingAutoAdopts covers brief step 1(d): an un-adopted
// worktree under the managed root stays un-adopted. remove refuses it even
// with force, sweep leaves it alone as sidecar-less, and neither
// writes a sidecar behind the user's back — adoption is explicit only.
func TestWorktreeAdopt_NothingAutoAdopts(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	strayPath := r.addUnmanagedWorktreeFixture(t, "stray-lane", "stray-lane")
	metaDir := r.metaDir(t, r.canonicalMain(t))

	if _, err := r.listOp(t); err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "stray-lane"); scErr == nil {
		t.Fatal("list auto-adopted the unmanaged worktree")
	}

	if _, err := r.removeOp(t, map[string]any{"name": "stray-lane", "force": true}); err == nil {
		t.Fatal("remove accepted an un-adopted worktree")
	}
	if _, err := os.Stat(strayPath); err != nil {
		t.Fatalf("remove took the un-adopted worktree: %v", err)
	}

	pruneOut, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if e := findSweepEntry(t, sweepEntries(t, pruneOut, "removed"), "stray-lane"); e != nil {
		t.Fatalf("sweep removed the un-adopted worktree: %+v", e)
	}
	skipped := findSweepEntry(t, sweepEntries(t, pruneOut, "skipped"), "stray-lane")
	if skipped == nil {
		t.Fatal("sweep did not report the un-adopted worktree as skipped")
	}
	if skipped["reason"] != "sidecar-less" {
		t.Errorf("sweep skip reason = %v, want sidecar-less", skipped["reason"])
	}

	if _, statErr := os.Stat(strayPath); statErr != nil {
		t.Errorf("un-adopted worktree was destroyed: %v", statErr)
	}
	if _, scErr := worktree.ReadSidecar(metaDir, "stray-lane"); scErr == nil {
		t.Error("remove/sweep auto-adopted the unmanaged worktree")
	}
}

// A worktree with no record stays unmanaged when a record elsewhere has its
// name.
func TestStraySharingARecordNameStaysUnmanaged(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	projectID := resolvedProjectID(t, r.s.currentEnv(), r.mainRoot)
	recorded := r.createAndLeave(t, "twin")
	custom, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-dir-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	r.s.cfg.WorktreeDir = custom
	stray := r.addUnmanagedWorktreeAt(t, filepath.Join(custom, projectID, "twin"), "twin-stray")

	res, err := r.s.worktreeList(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Path != recorded || len(res.Unmanaged) != 1 || res.Unmanaged[0].Path != stray {
		t.Fatalf("managed = %+v, unmanaged = %+v", res.Entries, res.Unmanaged)
	}
	if _, err := r.s.worktreeRemove(context.Background(), "twin", false, false, true); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Fatalf("remove touched the stray: %v", err)
	}
}

// REAL git: with worktree_dir inside the checkout, the user's own worktrees can
// sit in the same directory. No record names them, so no operation may treat
// them as evener's.
func TestUnrecordedWorktreesInTheCreationDirectoryAreNotManaged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	r.s.cfg.WorktreeDir = ".worktrees"
	mine := filepath.Join(r.canonicalMain(t), ".worktrees", "mine")
	away := filepath.Join(r.canonicalMain(t), ".worktrees", "away")
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "mine", mine)
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "away", away)
	if err := os.Rename(away, filepath.Join(packageFixtureTempDir(t, "worktree-away-*"), "away")); err != nil {
		t.Fatalf("move away: %v", err)
	}

	res, err := r.s.worktreeSweep(ctx, 0)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if res.RegistryPruned {
		t.Fatal("prune swept the registry over a worktree no record names")
	}
	r.porcelainEntry(t, away) // still registered

	if _, err := r.s.worktreeRemove(ctx, "mine", true, true, false); err == nil {
		t.Fatal("remove force deleted a worktree no record names")
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatalf("remove took the user's worktree: %v", err)
	}

	for _, enter := range []func() (WorktreeSwitchResult, error){
		func() (WorktreeSwitchResult, error) { return r.s.worktreeSwitchByName(ctx, "mine") },
		func() (WorktreeSwitchResult, error) { return r.s.worktreeSwitchByPath(ctx, mine) },
	} {
		if got, err := enter(); err != nil || got.Path != mine {
			t.Fatalf("switch = %+v, %v, want path %s", got, err, mine)
		}
		if r.porcelainEntry(t, mine).Locked {
			t.Fatal("switch locked a worktree no record names")
		}
		if _, err := r.s.worktreeExit(ctx); err != nil {
			t.Fatalf("exit: %v", err)
		}
	}

	launched := r.restoreWorktreeSession(t, schema.SessionMeta{ID: r.s.id, WorktreeRestoreRoot: r.mainRoot}, mine)
	if r.porcelainEntry(t, mine).Locked {
		t.Fatal("starting inside a worktree no record names locked it")
	}
	resumed := r.restoreWorktreeSession(t, schema.SessionMeta{
		ID: launched.id, WorktreePath: mine, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
	}, r.mainRoot)
	if got := resumed.currentEnv().WorkingDirectory(); got == mine || r.porcelainEntry(t, mine).Locked {
		t.Fatalf("resume took a worktree no record names (in %s)", got)
	}

	marker := worktree.FormatSessionMarker(r.s.id)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", marker, mine)
	r.s.unlockOwnManagedWorktreeAtClose(ctx)
	if !r.porcelainEntry(t, mine).Locked {
		t.Fatal("close unlocked a worktree no record names")
	}
}

// REAL git: the record a removed lane leaves for its branch says nothing about
// a worktree added there since.
func TestRemovedLanesRecordDoesNotClaimItsName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	lane := r.createAndLeave(t, "x")
	dead := r.removeAndAddByHand(t, "x", lane)

	if res, err := r.s.worktreeSwitchByName(ctx, "x"); err != nil || res.Path != lane {
		t.Fatalf("switch by name = %+v, %v, want path %s", res, err, lane)
	}
	if r.porcelainEntry(t, lane).Locked || r.s.Meta().WorktreeManaged {
		t.Error("switch by name took the worktree for evener's")
	}
	if _, err := r.s.worktreeExit(ctx); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if _, err := r.s.worktreeRemove(ctx, "x", true, true, true); err == nil {
		t.Error("remove took a worktree no record names")
	}
	if sc, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), "x"); err != nil || sc != dead {
		t.Errorf("record = %+v (err %v), want it left for the branch", sc, err)
	}

	if _, err := r.s.worktreeAdopt(ctx, lane); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	r.assertLaneManageable(t, "x", lane)
}

// A delegate lane's record can keep a branch named otherwise. Taking the name
// over would leave that branch with no record.
func TestAdoptKeepsARecordOfAnotherBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	metaDir := r.metaDir(t, r.canonicalMain(t))
	lane := r.createAndLeave(t, "x")
	r.removeAndAddByHand(t, "x", lane)
	wtGit(t, r.mainRoot, "branch", "kept")
	if err := worktree.UpdateSidecar(metaDir, "x", func(sc *worktree.Sidecar) { sc.Branch = "kept" }); err != nil {
		t.Fatalf("UpdateSidecar: %v", err)
	}
	if res, err := r.s.worktreeAdopt(context.Background(), lane); err == nil {
		t.Errorf("adopt = %+v, want a refusal", res)
	}
	if sc, err := worktree.ReadSidecar(metaDir, "x"); err != nil || sc.Branch != "kept" || !sc.WorktreeRemoved {
		t.Errorf("record = %+v (err %v), want it unchanged", sc, err)
	}
}
