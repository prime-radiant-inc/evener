package plugins

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/envvars"
)

func TestSeedDefaultMarketplaces_FirstRunOnly(t *testing.T) {
	m := NewManager(t.TempDir())

	seeded, err := m.SeedDefaultMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if !seeded {
		t.Fatal("first run should seed")
	}
	mk, _ := m.ListMarketplaces(context.Background())
	if _, ok := mk["claude-plugins-official"]; !ok {
		t.Fatalf("official marketplace not seeded: %v", mk)
	}
	if _, ok := mk["superpowers-marketplace"]; !ok {
		t.Fatalf("superpowers marketplace not seeded: %v", mk)
	}

	// second run: no-op (respects user removals)
	seeded, err = m.SeedDefaultMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if seeded {
		t.Fatal("second run should NOT re-seed")
	}

	// a user who removes a seeded marketplace and re-runs must not get it back
	if err := m.RemoveMarketplace(context.Background(), "superpowers-marketplace"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := m.SeedDefaultMarketplaces(context.Background()); err != nil {
		t.Fatalf("third seed: %v", err)
	}
	mk, _ = m.ListMarketplaces(context.Background())
	if _, ok := mk["superpowers-marketplace"]; ok {
		t.Fatal("removed seed was re-added")
	}
}

// Seeding looks for the marketplaces file before it queues for the store lock
// and looks again once it holds it: whoever held the lock first may have
// written the file, and the defaults must not replace what it wrote.
func TestSeedDefaultMarketplaces_LeavesAFileWrittenWhileItWaitedForTheLock(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	written := Marketplaces{"mine": {Source: Source{Kind: SourceGitHub, Repo: "acme/mine"}}}
	orig := marketplaceAcquireLock
	t.Cleanup(func() { marketplaceAcquireLock = orig }) // package-wide seam: keep this test serial.
	marketplaceAcquireLock = func(ctx context.Context, path string, timeout time.Duration) (func(), error) {
		release, err := orig(ctx, path, timeout)
		if err != nil {
			return nil, err
		}
		// The lock holder finishes its own write just as the lock is handed over.
		if err := m.saveMarketplaces(written); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}

	seeded, err := m.SeedDefaultMarketplaces(context.Background())
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if seeded {
		t.Fatal("seeded over a marketplaces file written while it waited")
	}
	got, err := m.loadMarketplaces()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["mine"].Source.Repo != "acme/mine" {
		t.Fatalf("marketplaces = %+v, want only the entry the other writer saved", got)
	}
}

// A store whose marketplaces file cannot even be looked up (its root is a
// file) is reported, and nothing is created in its place.
func TestSeedDefaultMarketplaces_ReportsAStoreItCannotLookIn(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	if err := os.WriteFile(root, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(root)
	m.Stderr = io.Discard

	seeded, err := m.SeedDefaultMarketplaces(context.Background())
	if err == nil || seeded {
		t.Fatalf("SeedDefaultMarketplaces = %v, %v; want an error and no seed", seeded, err)
	}
	if info, statErr := os.Stat(root); statErr != nil || !info.Mode().IsRegular() {
		t.Fatalf("the store root file was replaced: %v, %v", info, statErr)
	}
}

// Only a marketplaces file that is known to be missing is seeded. A lookup that
// fails for another reason, before the lock or under it, says nothing about
// whether the user has one, so the file that is there keeps its contents. The
// lookup is faulted because a real directory that refuses it refuses the write
// too, which would hide a seed that went ahead.
func TestSeedDefaultMarketplaces_AFailedLookupNeverReplacesTheFile(t *testing.T) {
	fault := errors.New("input/output error")
	for _, test := range []struct {
		name    string
		lookups []error // one per lookup, in order
	}{
		{"before the lock", []error{fault, fault}},
		{"under the lock", []error{fs.ErrNotExist, fault}},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			m.Stderr = io.Discard
			if err := m.saveMarketplaces(Marketplaces{"mine": {Source: Source{Kind: SourceGitHub, Repo: "acme/mine"}}}); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(m.marketplacesFile())
			if err != nil {
				t.Fatal(err)
			}
			orig := marketplaceStat
			t.Cleanup(func() { marketplaceStat = orig }) // package-wide seam: keep this test serial.
			lookups := test.lookups
			marketplaceStat = func(path string) (os.FileInfo, error) {
				if path != m.marketplacesFile() || len(lookups) == 0 {
					return orig(path)
				}
				err := lookups[0]
				lookups = lookups[1:]
				return nil, err
			}

			seeded, err := m.SeedDefaultMarketplaces(context.Background())
			if seeded || !errors.Is(err, fault) {
				t.Fatalf("SeedDefaultMarketplaces = %v, %v; want the lookup error and no seed", seeded, err)
			}
			after, err := os.ReadFile(m.marketplacesFile())
			if err != nil || !bytes.Equal(after, before) {
				t.Fatalf("marketplaces file = %q, %v; want it unchanged", after, err)
			}
		})
	}
}

// SeedDefaultMarketplaces returns m.saveMarketplaces' error directly, so its
// own atomicWriteFile error - naming this machine's absolute plugin-store
// path - must already be scrubbed by the time it gets here; SeedDefaultMarketplaces
// itself has no marketplace name to wrap it with (it seeds several at once).
func TestSeedDefaultMarketplaces_SaveFailureNamesNoPath(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	path := m.marketplacesFile()
	origWrite := marketplaceAtomicWriteFile
	t.Cleanup(func() { marketplaceAtomicWriteFile = origWrite })
	marketplaceAtomicWriteFile = func(string, []byte, os.FileMode) error {
		return &fs.PathError{Op: "write", Path: path, Err: errors.New("permission denied")}
	}

	_, err := m.SeedDefaultMarketplaces(context.Background())
	if err == nil {
		t.Fatal("SeedDefaultMarketplaces = nil, want the failed save reported")
	}
	if strings.Contains(err.Error(), path) {
		t.Fatalf("err = %v, want no absolute path in the client-facing error", err)
	}
	if !strings.Contains(err.Error(), marketplacesFileName) {
		t.Fatalf("err = %v, want it to name %s", err, marketplacesFileName)
	}
}

func TestBrowse_LazyFetchesSeededPointer(t *testing.T) {
	skipWithoutGit(t)
	// a real local git marketplace, registered as an unfetched pointer
	mktRepo := makeMarketplaceRepo(t, "acme") // helper in marketplaces_helpers_test.go: builds a git repo with marketplace.json name "acme"
	m := NewManager(t.TempDir())
	// seed a pointer (empty InstallLocation) directly
	if err := m.saveMarketplaces(Marketplaces{"acme": {Source: Source{Kind: SourceURL, URL: mktRepo}}}); err != nil {
		t.Fatal(err)
	}
	cat, err := m.Browse(context.Background(), "acme")
	if err != nil {
		t.Fatalf("Browse lazy-fetch: %v", err)
	}
	if cat.Name != "acme" {
		t.Fatalf("catalog = %+v", cat)
	}
	// InstallLocation now backfilled
	mk, _ := m.ListMarketplaces(context.Background())
	if mk["acme"].InstallLocation == "" {
		t.Fatal("InstallLocation not backfilled after lazy fetch")
	}
}

// A lazy fetch that cannot record where the clone went is a failure: the caller
// must not be served a catalog the store does not know it has.
func TestBrowse_AFetchThatCannotBeRecordedFails(t *testing.T) {
	skipWithoutGit(t)
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	pointer := Marketplaces{"acme": {Source: Source{Kind: SourceURL, URL: makeMarketplaceRepo(t, "acme")}}}
	if err := m.saveMarketplaces(pointer); err != nil {
		t.Fatal(err)
	}
	origWrite := marketplaceAtomicWriteFile
	t.Cleanup(func() { marketplaceAtomicWriteFile = origWrite })
	marketplaceAtomicWriteFile = func(string, []byte, os.FileMode) error { return errors.New("disk full") }

	if cat, err := m.Browse(context.Background(), "acme"); err == nil {
		t.Fatalf("Browse = %+v, want the failed save reported", cat)
	}
	mk, err := m.ListMarketplaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := mk["acme"].InstallLocation; got != "" {
		t.Fatalf("InstallLocation = %q after a failed save, want none", got)
	}
}

// A store root that is not an absolute path — none could be resolved at all,
// or one that names a directory relative to wherever the process happens to be
// — leaves every path under it relative. Seeding would then write
// known_marketplaces.json and take its lock in the working directory, which is
// somebody's project. Every launch path seeds on the way past, so refusing is
// the whole answer: the callers already carry a seeding failure as a warning.
func TestSeedDefaultMarketplaces_RefusesAStoreRootThatIsNotResolved(t *testing.T) {
	tests := []struct {
		name    string
		manager func(t *testing.T) *Manager
		wantErr string
	}{
		{
			name: "no root could be resolved",
			manager: func(t *testing.T) *Manager {
				t.Setenv(envvars.XDGConfigHome.Name, "")
				restoreHome := pluginUserHomeDir
				pluginUserHomeDir = func() (string, error) { return "", errors.New("no home directory") }
				t.Cleanup(func() { pluginUserHomeDir = restoreHome })
				return NewManager("")
			},
			wantErr: "no plugin store root is configured",
		},
		{
			name:    "the root names a relative directory",
			manager: func(*testing.T) *Manager { return NewManager("store") },
			wantErr: "not an absolute path",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cwd := t.TempDir()
			t.Chdir(cwd)

			seeded, err := test.manager(t).SeedDefaultMarketplaces(context.Background())
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("SeedDefaultMarketplaces error = %v, want %q", err, test.wantErr)
			}
			if seeded {
				t.Error("reported a seed against a root it refused")
			}
			entries, err := os.ReadDir(cwd)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("seeding wrote %v into the working directory", entries)
			}
		})
	}
}

// A caller that has given up does not seed: the seed waits on the store lock
// under the caller's context and writes nothing once it is canceled.
func TestSeedDefaultMarketplaces_ACanceledCallerSeedsNothing(t *testing.T) {
	m := NewManager(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := m.SeedDefaultMarketplaces(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("SeedDefaultMarketplaces = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(m.marketplacesFile()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a canceled seed wrote the marketplaces file: %v", err)
	}
}
