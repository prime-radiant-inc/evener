package plugins

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

func TestRefreshMarketplace_ClonesUnfetchedSeed(t *testing.T) {
	skipWithoutGit(t)
	mktRepo := makeMarketplaceRepo(t, "acme")
	m := NewManager(t.TempDir())
	if err := m.saveMarketplaces(Marketplaces{"acme": {Source: Source{Kind: SourceURL, URL: mktRepo}}}); err != nil {
		t.Fatal(err)
	}
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("refresh unfetched seed: %v", err)
	}
	mk, _ := m.ListMarketplaces(context.Background())
	if mk["acme"].InstallLocation == "" {
		t.Fatal("refresh did not clone the unfetched seed")
	}
}

// TestRefreshMarketplace_RecoversWedgedCloneByStagedReclone pins the
// self-heal path: when git pull fails in the persistent clone (here wedged
// exactly the way a SIGKILLed git wedges it — a stale .git/index.lock),
// refresh falls back to a staged reclone and recovers instead of failing
// forever until the marketplace is removed and re-added.
func TestRefreshMarketplace_RecoversWedgedCloneByStagedReclone(t *testing.T) {
	skipWithoutGit(t)
	src := makeMarketplaceRepo(t, "acme")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: src})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	// Upstream gains a commit, so a refresh must move the index (and would
	// visibly pull new content).
	advanceGitRepo(t, src, "README.md", "new upstream content")
	// Wedge the clone: a stale lock makes every pull fail.
	if err := os.WriteFile(filepath.Join(ref.InstallLocation, ".git", "index.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("refresh did not self-heal a wedged clone: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(ref.InstallLocation, "README.md")); err != nil || string(b) != "new upstream content" {
		t.Fatalf("recovered clone lacks fresh upstream content: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(ref.InstallLocation, ".git", "index.lock")); !os.IsNotExist(err) {
		t.Fatalf("stale index.lock survived the reclone: %v", err)
	}
	for _, leftover := range []string{".staging", ".old"} {
		if _, err := os.Stat(m.marketplaceDir(leftover)); !os.IsNotExist(err) {
			t.Fatalf("reclone left %s behind: %v", leftover, err)
		}
	}
}

// TestRefreshMarketplace_FailedRecloneLeavesCloneUntouched pins the safety
// constraint of the staged reclone: if the fresh clone cannot be downloaded,
// the existing (possibly wedged) clone is left exactly as it was — never
// wiped — and the error reports both failures loudly.
func TestRefreshMarketplace_FailedRecloneLeavesCloneUntouched(t *testing.T) {
	m := NewManager(t.TempDir())
	installLoc := m.marketplaceDir("acme")
	if err := os.MkdirAll(installLoc, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(installLoc, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("still here"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := time.Unix(1000, 0).UTC()
	if err := m.saveMarketplaces(Marketplaces{"acme": {
		Source:          Source{Kind: SourceURL, URL: "https://example.invalid/repo.git"},
		InstallLocation: installLoc,
		LastUpdated:     before,
	}}); err != nil {
		t.Fatal(err)
	}
	origPull, origClone := marketplaceGitPull, marketplaceGitClone
	t.Cleanup(func() { marketplaceGitPull, marketplaceGitClone = origPull, origClone })
	marketplaceGitPull = func(context.Context, string) error { return errors.New("pull wedged") }
	marketplaceGitClone = func(context.Context, string, string, string, string) error { return errors.New("network down") }

	err := m.RefreshMarketplace(context.Background(), "acme")
	if err == nil {
		t.Fatal("refresh succeeded; want loud error when pull and reclone both fail")
	}
	if !strings.Contains(err.Error(), "pull wedged") || !strings.Contains(err.Error(), "network down") {
		t.Fatalf("err = %v, want both the pull and reclone failures reported", err)
	}
	b, readErr := os.ReadFile(sentinel)
	if readErr != nil || string(b) != "still here" {
		t.Fatalf("old clone touched by failed reclone: %q, %v", b, readErr)
	}
	if _, err := os.Stat(m.marketplaceDir(".staging")); !os.IsNotExist(err) {
		t.Fatalf("failed reclone left .staging behind: %v", err)
	}
	mk, _ := m.ListMarketplaces(context.Background())
	if !mk["acme"].LastUpdated.Equal(before) {
		t.Fatalf("LastUpdated advanced on failed refresh: %v", mk["acme"].LastUpdated)
	}
}

// A clone that fails partway leaves whatever it downloaded at the canonical
// path, because the fetch clears that directory before it starts. Nothing
// records the directory — the entry comes away unfetched — so the failed fetch
// has to take it away itself, the same discipline AddMarketplace applies to its
// staging directory. Both never-fetched fetch paths owe it: Browse's lazy clone
// and a refresh of a seeded pointer.
func TestFailedFetch_LeavesNoPartialClone(t *testing.T) {
	ctx := context.Background()
	origClone := marketplaceGitClone
	t.Cleanup(func() { marketplaceGitClone = origClone })

	// A clone that fails the way a broken download does: it puts a directory
	// and a file there, then reports the failure.
	marketplaceGitClone = func(_ context.Context, _, dest, _, _ string) error {
		if err := os.MkdirAll(dest, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dest, "partial"), []byte("half a clone"), 0o644); err != nil {
			return err
		}
		return errors.New("network down")
	}

	seeded := Marketplaces{"acme": {Source: Source{Kind: SourceURL, URL: "https://example.invalid/acme.git"}}}
	tests := []struct {
		name  string
		fetch func(m *Manager) error
	}{
		{"browse", func(m *Manager) error { _, err := m.Browse(ctx, "acme"); return err }},
		{"refresh", func(m *Manager) error { return m.RefreshMarketplace(ctx, "acme") }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			if err := m.saveMarketplaces(seeded); err != nil {
				t.Fatal(err)
			}

			if err := test.fetch(m); err == nil {
				t.Fatal("a failed clone was reported as success")
			}
			mustNotExist(t, m.marketplaceDir("acme"))
			mk, err := m.loadMarketplaces()
			if err != nil {
				t.Fatal(err)
			}
			if got := mk["acme"]; got != seeded["acme"] {
				t.Fatalf("entry = %+v, want it unchanged at %+v", got, seeded["acme"])
			}
		})
	}
}

// Refreshing a marketplace that is not registered says so.
func TestRefreshMarketplace_ReportsAnUnregisteredMarketplace(t *testing.T) {
	m, ctx := newManagerCtx(t)
	if err := m.RefreshMarketplace(ctx, "nowhere"); !errors.Is(err, ErrMarketplaceNotFound) {
		t.Fatalf("RefreshMarketplace = %v, want ErrMarketplaceNotFound", err)
	}
}

// An explicit refresh of a marketplace pinned to a tag or a sha (its clone is
// on a detached HEAD, which a pull cannot move) neither pulls nor reclones; it
// confirms the pinned catalog current (#3844).
func TestRefreshMarketplace_APinnedCloneIsNotRecloned(t *testing.T) {
	skipWithoutGit(t)
	tagRepo := makeMarketplaceRepo(t, "tagged")
	gittest.Run(t, tagRepo, "tag", "v1")
	shaRepo := makeMarketplaceRepo(t, "pinned")
	head := gittest.Run(t, shaRepo, "rev-parse", "HEAD")
	m := NewManager(t.TempDir())
	for _, src := range []Source{{Kind: SourceURL, URL: tagRepo, Ref: "v1"}, {Kind: SourceURL, URL: shaRepo, Sha: head}} {
		if _, err := m.AddMarketplace(context.Background(), "", src); err != nil {
			t.Fatalf("AddMarketplace %s: %v", src.URL, err)
		}
	}
	realClone, realPull := marketplaceGitClone, marketplaceGitPull
	t.Cleanup(func() { marketplaceGitClone, marketplaceGitPull = realClone, realPull })
	gits := 0
	marketplaceGitClone = func(ctx context.Context, url, dir, ref, sha string) error {
		gits++
		return realClone(ctx, url, dir, ref, sha)
	}
	marketplaceGitPull = func(ctx context.Context, dir string) error {
		gits++
		return realPull(ctx, dir)
	}
	later := time.Now().Add(time.Hour).UTC()
	m.Now = func() time.Time { return later }
	for _, name := range []string{"tagged", "pinned"} {
		if err := m.RefreshMarketplace(context.Background(), name); err != nil {
			t.Fatalf("RefreshMarketplace %s: %v", name, err)
		}
	}
	if gits != 0 {
		t.Fatalf("refreshing pinned marketplaces ran %d pulls or clones, want none", gits)
	}
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tagged", "pinned"} {
		if !mk[name].LastUpdated.Equal(later) {
			t.Fatalf("%s LastUpdated = %v, want the refresh's time %v", name, mk[name].LastUpdated, later)
		}
	}
}

// A refresh that brings nothing new still confirms the catalog current
// (LastUpdated, which doctor's staleness warning reads), but reports no store
// change: nothing is broadcast and no update check's answers are retired.
// One that pulls a change reports it.
func TestRefreshMarketplace_ANoOpRefreshReportsNoChange(t *testing.T) {
	skipWithoutGit(t)
	src := makeMarketplaceRepo(t, "acme")
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: src})
	reports := recordStoreChanges(m)
	later := time.Now().Add(time.Hour).UTC()
	m.Now = func() time.Time { return later }
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 0 {
		t.Fatalf("a refresh that pulled nothing reported %v", *reports)
	}
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !mk["acme"].LastUpdated.Equal(later) {
		t.Fatalf("LastUpdated = %v, want the no-op refresh's time %v", mk["acme"].LastUpdated, later)
	}
	advanceGitRepo(t, src, "README.md", "new upstream content")
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 1 || !(*reports)[0].Marketplaces {
		t.Fatalf("a refresh that pulled a change reported %v, want one marketplaces change", *reports)
	}
}

// A pinned marketplace whose clone is broken is repaired by a refresh, as
// doctor's remediation says: only an intact pinned clone is left as it is.
func TestRefreshMarketplace_ABrokenPinnedCloneIsRecloned(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "tagged")
	gittest.Run(t, repo, "tag", "v1")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "v1"})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	catalog := filepath.Join(ref.InstallLocation, ".claude-plugin", "marketplace.json")
	if err := os.Remove(catalog); err != nil {
		t.Fatal(err)
	}
	if err := m.RefreshMarketplace(context.Background(), "tagged"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if _, err := os.Stat(catalog); err != nil {
		t.Fatalf("refreshing a pinned marketplace with no catalog left it broken: %v", err)
	}
}

// A marketplace that pins nothing but whose clone was left on a detached
// HEAD is not taken for pinned: a refresh puts it back on its branch.
func TestRefreshMarketplace_AnUnpinnedDetachedCloneIsRepaired(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "acme")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	gittest.Run(t, ref.InstallLocation, "checkout", "--quiet", "--detach")
	advanceGitRepo(t, repo, "README.md", "new upstream content")
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(ref.InstallLocation, "README.md")); err != nil || string(b) != "new upstream content" {
		t.Fatalf("a detached unpinned clone was not refreshed: %q, %v", b, err)
	}
}

// A refresh that had to reclone a wedged clone reports a change even when the
// fresh clone lands on the same commit: the files it replaced were not what
// the commit holds.
func TestRefreshMarketplace_AHealingRecloneReportsAChange(t *testing.T) {
	skipWithoutGit(t)
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: makeMarketplaceRepo(t, "acme")})
	realPull := marketplaceGitPull
	t.Cleanup(func() { marketplaceGitPull = realPull })
	marketplaceGitPull = func(context.Context, string) error { return errors.New("wedged") }
	reports := recordStoreChanges(m)
	if err := m.RefreshMarketplace(context.Background(), "acme"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 1 || !(*reports)[0].Marketplaces {
		t.Fatalf("a healing reclone reported %v, want one marketplaces change", *reports)
	}
}

// A pinned clone moved off its pin is put back on it, never pulled along the
// branch it was moved to: a sha pin checked out on a branch, and a tag pin
// whose HEAD was moved to a later commit.
func TestRefreshMarketplace_APinnedCloneMovedOffItsPinIsPutBack(t *testing.T) {
	skipWithoutGit(t)
	shaRepo := makeMarketplaceRepo(t, "pinned")
	pin := gittest.Run(t, shaRepo, "rev-parse", "HEAD")
	advanceGitRepo(t, shaRepo, "README.md", "after the pin")
	tagRepo := makeMarketplaceRepo(t, "tagged")
	gittest.Run(t, tagRepo, "tag", "v1")
	tagged := gittest.Run(t, tagRepo, "rev-parse", "HEAD")
	advanceGitRepo(t, tagRepo, "README.md", "after the tag")
	later := gittest.Run(t, tagRepo, "rev-parse", "HEAD")
	m := NewManager(t.TempDir())
	shaRef, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: shaRepo, Sha: pin})
	if err != nil {
		t.Fatalf("AddMarketplace pinned: %v", err)
	}
	tagRef, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: tagRepo, Ref: "v1"})
	if err != nil {
		t.Fatalf("AddMarketplace tagged: %v", err)
	}
	gittest.Run(t, shaRef.InstallLocation, "checkout", "--quiet", "-B", "main", "origin/HEAD")
	gittest.Run(t, tagRef.InstallLocation, "checkout", "--quiet", "--detach", later)
	for name, want := range map[string]string{"pinned": pin, "tagged": tagged} {
		if err := m.RefreshMarketplace(context.Background(), name); err != nil {
			t.Fatalf("RefreshMarketplace %s: %v", name, err)
		}
		loc := shaRef.InstallLocation
		if name == "tagged" {
			loc = tagRef.InstallLocation
		}
		if got := gittest.Run(t, loc, "rev-parse", "HEAD"); got != want {
			t.Fatalf("%s HEAD after refresh = %s, want its pin %s", name, got, want)
		}
	}
}

// A sha pin written in upper case is the same commit as the clone's HEAD, so
// an intact clone is left as it is.
func TestRefreshMarketplace_AnUpperCaseShaPinIsIntact(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "pinned")
	pin := strings.ToUpper(gittest.Run(t, repo, "rev-parse", "HEAD"))
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: repo, Sha: pin})
	reports := recordStoreChanges(m)
	if err := m.RefreshMarketplace(context.Background(), "pinned"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 0 {
		t.Fatalf("refreshing an intact upper-case sha pin reported %v, want no change", *reports)
	}
}

// A ref that names both a tag and a branch other than the default is checked
// out at the tag, as git checkout resolves it, so it is a pin: an intact
// clone at the tag is left as it is.
func TestRefreshMarketplace_ARefNamingATagAndABranchIsTheTagsPin(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "shadowed")
	gittest.Run(t, repo, "tag", "rel")
	tagged := gittest.Run(t, repo, "rev-parse", "HEAD")
	gittest.Run(t, repo, "branch", "rel")
	gittest.Run(t, repo, "checkout", "--quiet", "rel")
	advanceGitRepo(t, repo, "README.md", "on the rel branch")
	gittest.Run(t, repo, "checkout", "--quiet", "-")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "rel"})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != tagged {
		t.Fatalf("the clone checked out %s, want the tag's %s (the fixture assumes checkout prefers the tag)", got, tagged)
	}
	reports := recordStoreChanges(m)
	if err := m.RefreshMarketplace(context.Background(), "shadowed"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if len(*reports) != 0 {
		t.Fatalf("refreshing an intact tag pin reported %v, want no change", *reports)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != tagged {
		t.Fatalf("HEAD after refresh = %s, want the tag's %s", got, tagged)
	}
}

// A ref that names a branch is not a pin: a refresh follows the branch's tip.
func TestRefreshMarketplace_ABranchRefFollowsItsTip(t *testing.T) {
	skipWithoutGit(t)
	repo := makeMarketplaceRepo(t, "branching")
	gittest.Run(t, repo, "checkout", "--quiet", "-b", "release")
	advanceGitRepo(t, repo, "README.md", "release one")
	firstTip := gittest.Run(t, repo, "rev-parse", "HEAD")
	gittest.Run(t, repo, "checkout", "--quiet", "-")
	m := NewManager(t.TempDir())
	ref, err := m.AddMarketplace(context.Background(), "", Source{Kind: SourceURL, URL: repo, Ref: "release"})
	if err != nil {
		t.Fatalf("AddMarketplace: %v", err)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != firstTip {
		t.Fatalf("the clone is at %s, want the release branch tip %s", got, firstTip)
	}

	gittest.Run(t, repo, "checkout", "--quiet", "release")
	advanceGitRepo(t, repo, "README.md", "release two")
	nextTip := gittest.Run(t, repo, "rev-parse", "HEAD")
	gittest.Run(t, repo, "checkout", "--quiet", "-")
	if err := m.RefreshMarketplace(context.Background(), "branching"); err != nil {
		t.Fatalf("RefreshMarketplace: %v", err)
	}
	if got := gittest.Run(t, ref.InstallLocation, "rev-parse", "HEAD"); got != nextTip {
		t.Fatalf("HEAD after refresh = %s, want the moved release tip %s", got, nextTip)
	}
}

// A clone whose branch check fails for a reason other than a missing ref is
// not taken for pinned: the check refreshes it and warns of the failure.
func TestCheckUpdates_ABranchCheckThatFailsIsNotAPin(t *testing.T) {
	f := installURLPlugin(t, unpinned)
	mk, err := f.m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	ref := mk["acme"]
	ref.Source.Ref = "main"
	mk["acme"] = ref
	if err := f.m.writeMarketplaces(mk); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ref.InstallLocation, ".git", "config"), []byte("[broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	checkThenList(t, f.m)
	if w := f.warnings(); !strings.Contains(w, `refreshing marketplace "acme"`) {
		t.Fatalf("a marketplace whose branch check failed was skipped without a warning: %q", w)
	}
}
