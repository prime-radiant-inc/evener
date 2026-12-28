package htmlapps

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/gittest"
)

// Not parallel: it sets environment variables with t.Setenv.
func TestPublishImmutableAndScoped(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	src := filepath.Join(t.TempDir(), "入力.HTML")
	raw := []byte("<p>café</p>\r\n")
	if err := os.WriteFile(src, raw, 0600); err != nil {
		t.Fatal(err)
	}
	open := func(string) (*os.File, error) { return os.Open(src) }
	t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(root, "wrong"))
	t.Setenv("GIT_CONFIG_COUNT", "bogus")
	const n = 4
	var wg sync.WaitGroup
	ds := make([]Display, n)
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			ds[i], errs[i] = Publish(ctx, root, "one", "call", "nested/入力.HTML", open)
		})
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil || ds[i] != ds[0] {
			t.Fatalf("publish %d: %+v %v", i, ds[i], errs[i])
		}
	}
	d := ds[0]
	if d.SizeBytes != len(raw) || d.SnapshotRef == "" {
		t.Fatal(d)
	}
	if _, _, err := Read(ctx, root, "two", d.DisplayID); err == nil {
		t.Fatal("cross-session read")
	}
	second, err := Publish(ctx, root, "two", "call", "nested/入力.HTML", open)
	if err != nil || second.BlobOID != d.BlobOID || second.DisplayID == d.DisplayID {
		t.Fatal(second, err)
	}
	if err = os.Remove(src); err != nil {
		t.Fatal(err)
	}
	replay, err := Publish(ctx, root, "one", "call", d.Path, open)
	if err != nil || replay != d {
		t.Fatal(replay, err)
	}
	got, b, err := Read(ctx, root, "one", d.DisplayID)
	if err != nil || got != d || !bytes.Equal(b, raw) {
		t.Fatal(got, b, err)
	}
}

func TestPublishInputBoundaries(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := filepath.Join(t.TempDir(), "f")
	open := func(string) (*os.File, error) { return os.Open(src) }
	for _, path := range []string{"", "../f.html", "d/../f.html", "/f.html", "https://a/f.html", "data:f.html", "a.htm", "bad\x00.html", "\xff.html"} {
		if _, err := Publish(t.Context(), root, "s", "c", path, open); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q: %v", path, err)
		}
	}
	for _, tt := range []struct {
		b   []byte
		err error
	}{{bytes.Repeat([]byte("a"), MaxBytes+1), ErrOversized}, {[]byte{255}, ErrInvalid}, {bytes.Repeat([]byte("a"), MaxBytes), nil}} {
		if err := os.WriteFile(src, tt.b, 0600); err != nil {
			t.Fatal(err)
		}
		_, err := Publish(t.Context(), root, "s", "c", "a.html", open)
		if !errors.Is(err, tt.err) {
			t.Fatalf("size %d: %v", len(tt.b), err)
		}
	}
}

func TestMissingBlobNeverRepublishesSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := filepath.Join(t.TempDir(), "app.html")
	if err := os.WriteFile(src, []byte("blue"), 0600); err != nil {
		t.Fatal(err)
	}
	open := func(string) (*os.File, error) { return os.Open(src) }
	d, err := Publish(t.Context(), root, "s", "call", "app.html", open)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate loss of this test repository's one loose source object. The
	// metadata tree and ref still exist; a retry may not replace the source.
	ctx := t.Context()
	repo, ref, _ := location(root, "s", d.DisplayID)
	if oid := gittest.Run(t, repo, "rev-parse", "--verify", ref+":source.html"); oid != d.BlobOID {
		t.Fatal(oid)
	}
	object := filepath.Join(repo, "objects", d.BlobOID[:2], d.BlobOID[2:])
	if err = os.Remove(object); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(src, []byte("pink"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Publish(t.Context(), root, "s", "call", "app.html", open); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
	if _, _, err = Read(t.Context(), root, "s", d.DisplayID); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
	wrong := d
	wrong.Path = "other.html"
	if _, err := Inherit(ctx, root, "s", "mismatch", wrong); err == nil {
		t.Fatal("inherited a mismatched record")
	}
	_, dst, _ := location(root, "blocked", d.DisplayID)
	gittest.Run(t, repo, "update-ref", dst, ref+":display.json")
	if _, err := Inherit(ctx, root, "s", "blocked", d); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
	for range 2 { // Replaying the same pin must also preserve the unavailable source.
		if b, err := Inherit(ctx, root, "s", "child", d); err != nil || b != nil {
			t.Errorf("missing draft = %q, %v", b, err)
		}
	}
	if err := os.WriteFile(object, []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Inherit(ctx, root, "s", "corrupt", d); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
}

func TestInheritRejectsDifferentMissingSource(t *testing.T) {
	t.Parallel()
	ctx, root := t.Context(), t.TempDir()
	d := publishForCollect(ctx, t, root, "parent", "blue")
	repo, ref, _ := location(root, "parent", d.DisplayID)
	entries := gittest.Run(t, repo, "ls-tree", ref)
	missing := gittest.Run(t, repo, "hash-object", "--stdin")
	tree, err := git(ctx, repo, []byte(strings.Replace(entries, d.BlobOID, missing, 1)+"\n"), "mktree", "--missing")
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "update-ref", ref, string(bytes.TrimSpace(tree)))
	if _, err := Inherit(ctx, root, "parent", "child", d); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
}

// Release removes this session's refs. Collection runs separately at startup.
func TestReleaseSessionDropsRefsRetainsObjects(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	parent := publishForCollect(ctx, t, root, "one", "forked")
	if _, err := Inherit(ctx, root, "one", "two", parent); err != nil {
		t.Fatal(err)
	}
	solo := publishForCollect(ctx, t, root, "solo", "unpinned")
	if err := ReleaseSession(ctx, root, "one"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Read(ctx, root, "one", parent.DisplayID); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
	if _, err := Inherit(ctx, root, "one", "three", parent); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
	if _, b, err := Read(ctx, root, "two", parent.DisplayID); err != nil || string(b) != "forked" {
		t.Fatal(string(b), err)
	}
	if err := ReleaseSession(ctx, root, "solo"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Read(ctx, root, "solo", solo.DisplayID); !errors.Is(err, ErrStorage) {
		t.Fatal(err)
	}
	if _, err := git(ctx, filepath.Join(root, "html-apps.git"), nil, "cat-file", "-e", solo.BlobOID); err != nil {
		t.Fatal(err)
	}
}

// Git protects objects reachable from a recent tree, so age the whole store.
func ageStoreObjects(t *testing.T, stateDir string) {
	t.Helper()
	old := time.Now().Add(-3 * 7 * 24 * time.Hour)
	err := filepath.WalkDir(filepath.Join(stateDir, "html-apps.git", "objects"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		return os.Chtimes(path, old, old)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func publishForCollect(ctx context.Context, t *testing.T, stateDir, session, body string) Display {
	t.Helper()
	src := filepath.Join(t.TempDir(), "app.html")
	if err := os.WriteFile(src, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	open := func(string) (*os.File, error) { return os.Open(src) }
	d, err := Publish(ctx, stateDir, session, "call", "app.html", open)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Not parallel: checkCollectPrunes changes the working directory with t.Chdir.
func TestCollectPrunesAgedUnreferencedObjects(t *testing.T) {
	t.Run("absolute", func(t *testing.T) {
		base := t.TempDir()
		checkCollectPrunes(t, filepath.Join(base, "[state]"), filepath.Join(base, "[[]state]", "projects", "*"))
	})
	t.Run("relative", func(t *testing.T) {
		checkCollectPrunes(t, filepath.Join(t.TempDir(), "[state]"), "projects/*")
	})
}

func checkCollectPrunes(t *testing.T, cwd, glob string) {
	ctx := t.Context()
	root := filepath.Join(cwd, "projects")
	aged := filepath.Join(root, "aged-0000000000")
	fresh := filepath.Join(root, "fresh-0000000000")
	empty := filepath.Join(root, "empty-0000000000")
	unmatched := filepath.Join(aged, "projects", filepath.Base(aged))
	for _, dir := range []string{aged, fresh, empty, unmatched} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	gone := publishForCollect(ctx, t, aged, "gone", "aged-unreferenced")
	if err := ReleaseSession(ctx, aged, "gone"); err != nil {
		t.Fatal(err)
	}
	forked := publishForCollect(ctx, t, aged, "parent", "forked-source")
	if _, err := Inherit(ctx, aged, "parent", "child", forked); err != nil {
		t.Fatal(err)
	}
	if err := ReleaseSession(ctx, aged, "parent"); err != nil {
		t.Fatal(err)
	}
	ageStoreObjects(t, aged)
	recent := publishForCollect(ctx, t, fresh, "recent", "recent-unreferenced")
	if err := ReleaseSession(ctx, fresh, "recent"); err != nil {
		t.Fatal(err)
	}
	other := publishForCollect(ctx, t, unmatched, "other", "unmatched-unreferenced")
	if err := ReleaseSession(ctx, unmatched, "other"); err != nil {
		t.Fatal(err)
	}
	ageStoreObjects(t, unmatched)

	t.Chdir(cwd)
	repo := filepath.Join(aged, "html-apps.git")
	otherRepo := filepath.Join(unmatched, "html-apps.git")
	for _, blob := range []struct{ repo, oid string }{
		{repo, gone.BlobOID}, {repo, forked.BlobOID},
		{filepath.Join(fresh, "html-apps.git"), recent.BlobOID}, {otherRepo, other.BlobOID},
	} {
		if _, err := git(ctx, blob.repo, nil, "cat-file", "-e", blob.oid); err != nil {
			t.Fatalf("missing blob %s in %s before collection: %v", blob.oid, blob.repo, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(empty, "html-apps.git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("unexpected store before collection:", err)
	}

	if err := Collect(ctx, glob); err != nil {
		t.Errorf("Collect(%q): %v", glob, err)
	}
	if _, err := git(ctx, repo, nil, "cat-file", "-e", gone.BlobOID); err == nil {
		t.Error("aged unreferenced blob survived collection")
	}
	if _, err := git(ctx, otherRepo, nil, "cat-file", "-e", other.BlobOID); err != nil {
		t.Errorf("unmatched blob %s missing after collection: %v", other.BlobOID, err)
	}
	if _, b, err := Read(ctx, aged, "child", forked.DisplayID); err != nil || string(b) != "forked-source" {
		t.Fatal(string(b), err)
	}
	if _, err := git(ctx, repo, nil, "cat-file", "-e", forked.BlobOID); err != nil {
		t.Fatal("blob pinned by the fork's retained ref was collected")
	}
	if _, err := git(ctx, filepath.Join(fresh, "html-apps.git"), nil, "cat-file", "-e", recent.BlobOID); err != nil {
		t.Fatal("recent released blob collected inside the grace")
	}
	if _, err := os.Lstat(filepath.Join(empty, "html-apps.git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("collection created a store:", err)
	}
}

func TestCollectSkipsSymlinkedStores(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	target := t.TempDir()
	linked := publishForCollect(ctx, t, target, "gone", "symlinked-target")
	if err := ReleaseSession(ctx, target, "gone"); err != nil {
		t.Fatal(err)
	}
	ageStoreObjects(t, target)
	root := t.TempDir()
	linkedProj := filepath.Join(root, "failing-0000000000")
	healthyProj := filepath.Join(root, "healthy-0000000000")
	for _, dir := range []string{linkedProj, healthyProj} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	// The store symlink points at a real store, and a project symlink
	// resolves to the same store: neither route may collect it. The failing
	// store sorts first, so a pass that stopped at it would skip the healthy one.
	if err := os.Symlink(filepath.Join(target, "html-apps.git"), filepath.Join(linkedProj, "html-apps.git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "mirror-0000000000")); err != nil {
		t.Fatal(err)
	}
	released := publishForCollect(ctx, t, healthyProj, "gone", "aged-unreferenced")
	if err := ReleaseSession(ctx, healthyProj, "gone"); err != nil {
		t.Fatal(err)
	}
	ageStoreObjects(t, healthyProj)

	err := Collect(ctx, filepath.Join(root, "*"))
	if !errors.Is(err, ErrStorage) {
		t.Fatal("symlinked store was not reported:", err)
	}
	if _, err := git(ctx, filepath.Join(target, "html-apps.git"), nil, "cat-file", "-e", linked.BlobOID); err != nil {
		t.Fatal("collection followed a symlink to the target store")
	}
	if _, err := git(ctx, filepath.Join(healthyProj, "html-apps.git"), nil, "cat-file", "-e", released.BlobOID); err == nil {
		t.Fatal("pass stopped at the unsafe store")
	}
}

func TestCollectReportsMalformedGlob(t *testing.T) {
	t.Parallel()
	if err := Collect(t.Context(), filepath.Join(t.TempDir(), "[")); !errors.Is(err, filepath.ErrBadPattern) {
		t.Fatal("malformed pattern was not reported:", err)
	}
}

// TestCollectReleasesOnlyConfirmedDeletedSessions pins the retry contract for
// pin cleanup a completed deletion could not finish: a startup collection
// releases refs only with positive evidence, a tombstone beside a definitely
// absent metadata file. A tombstone with metadata still present is a resumable
// session, and metadata absence without a tombstone is not a deletion.
func TestCollectReleasesOnlyConfirmedDeletedSessions(t *testing.T) {
	t.Parallel()
	ctx, base := t.Context(), t.TempDir()
	root := filepath.Join(base, "projects", "one-0000000000")
	sessionsDir := schema.SessionsDir(root)
	if err := os.MkdirAll(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSessionsFile := func(session, suffix string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sessionsDir, session+suffix), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	deleted := publishForCollect(ctx, t, root, "deleted", "deleted-source")
	tombstoned := publishForCollect(ctx, t, root, "tombstoned", "tombstoned-source")
	absent := publishForCollect(ctx, t, root, "absent", "absent-source")
	live := publishForCollect(ctx, t, root, "live", "live-source")
	writeSessionsFile("deleted", schema.SessionMetaTombstoneSuffix)
	writeSessionsFile("tombstoned", schema.SessionMetaTombstoneSuffix)
	writeSessionsFile("tombstoned", schema.SessionMetaSuffix)
	writeSessionsFile("live", schema.SessionMetaSuffix)

	if err := Collect(ctx, filepath.Join(base, "projects", "*")); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if _, _, err := Read(ctx, root, "deleted", deleted.DisplayID); !errors.Is(err, ErrStorage) {
		t.Fatalf("confirmed deletion kept its pin: %v", err)
	}
	for _, retained := range []struct {
		session string
		display Display
	}{
		{"tombstoned", tombstoned},
		{"absent", absent},
		{"live", live},
	} {
		if _, _, err := Read(ctx, root, retained.session, retained.display.DisplayID); err != nil {
			t.Fatalf("%s lost its pin: %v", retained.session, err)
		}
	}
}

// TestCollectRejectsDeletionEvidenceOutsideTheLocalBucket pins the startup
// retry to evidence that belongs to the bucket being repaired. A sessions
// directory that links elsewhere, a tombstone that is itself a link, and
// metadata that survives only as a dangling link are all not proof that the
// local session was deleted, so its pin stays.
func TestCollectRejectsDeletionEvidenceOutsideTheLocalBucket(t *testing.T) {
	t.Parallel()
	ctx, base := t.Context(), t.TempDir()
	projects := filepath.Join(base, "projects")
	foreignSessions := schema.SessionsDir(filepath.Join(projects, "other-0000000000"))
	if err := os.MkdirAll(foreignSessions, 0o755); err != nil {
		t.Fatal(err)
	}
	foreignTombstone := filepath.Join(foreignSessions, "linked"+schema.SessionMetaTombstoneSuffix)
	if err := os.WriteFile(foreignTombstone, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := func(name string) string {
		t.Helper()
		dir := filepath.Join(projects, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	sessionsDir := func(name string) string {
		t.Helper()
		dir := schema.SessionsDir(root(name))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	linkedRoot := root("linked-0000000000")
	linked := publishForCollect(ctx, t, linkedRoot, "linked", "linked-source")
	if err := os.Symlink(foreignSessions, schema.SessionsDir(linkedRoot)); err != nil {
		t.Fatal(err)
	}

	danglingRoot := root("dangling-0000000000")
	danglingSessions := sessionsDir("dangling-0000000000")
	dangling := publishForCollect(ctx, t, danglingRoot, "dangling", "dangling-source")
	if err := os.WriteFile(filepath.Join(danglingSessions, "dangling"+schema.SessionMetaTombstoneSuffix), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "gone.meta.json"), filepath.Join(danglingSessions, "dangling"+schema.SessionMetaSuffix)); err != nil {
		t.Fatal(err)
	}

	symlinkedRoot := root("symlinked-0000000000")
	symlinkedSessions := sessionsDir("symlinked-0000000000")
	symlinked := publishForCollect(ctx, t, symlinkedRoot, "symlinked", "symlinked-source")
	if err := os.Symlink(foreignTombstone, filepath.Join(symlinkedSessions, "symlinked"+schema.SessionMetaTombstoneSuffix)); err != nil {
		t.Fatal(err)
	}

	controlRoot := root("control-0000000000")
	controlSessions := sessionsDir("control-0000000000")
	control := publishForCollect(ctx, t, controlRoot, "control", "control-source")
	if err := os.WriteFile(filepath.Join(controlSessions, "control"+schema.SessionMetaTombstoneSuffix), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Collect(ctx, filepath.Join(projects, "*")); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, retained := range []struct {
		name    string
		root    string
		session string
		display Display
	}{
		{"linked sessions directory", linkedRoot, "linked", linked},
		{"dangling metadata link", danglingRoot, "dangling", dangling},
		{"symlinked tombstone", symlinkedRoot, "symlinked", symlinked},
	} {
		if _, _, err := Read(ctx, retained.root, retained.session, retained.display.DisplayID); err != nil {
			t.Fatalf("%s released the local pin: %v", retained.name, err)
		}
	}
	if _, _, err := Read(ctx, controlRoot, "control", control.DisplayID); !errors.Is(err, ErrStorage) {
		t.Fatalf("confirmed deletion kept its pin: %v", err)
	}
}
