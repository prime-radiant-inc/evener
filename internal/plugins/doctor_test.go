package plugins

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testperm"
)

// findFinding returns the first finding whose Message contains substr, or
// fails the test if none matches.
func findFinding(t *testing.T, findings []DoctorFinding, substr string) DoctorFinding {
	t.Helper()
	for _, f := range findings {
		if strings.Contains(f.Message, substr) {
			return f
		}
	}
	t.Fatalf("no finding contains %q; findings=%+v", substr, findings)
	return DoctorFinding{}
}

// findFindingWithCheck selects a finding by its message and verifies its
// check, so a row setting both expectations keeps both assertions.
func findFindingWithCheck(t *testing.T, findings []DoctorFinding, check, substr string) DoctorFinding {
	t.Helper()
	f := findFinding(t, findings, substr)
	if f.Check != check {
		t.Fatalf("finding naming %q = %+v, want check %s; findings=%+v", substr, f, check, findings)
	}
	return f
}

// findCheck returns the first finding the named check produced, or fails the
// test.
func findCheck(t *testing.T, findings []DoctorFinding, check string) DoctorFinding {
	t.Helper()
	for _, f := range findings {
		if f.Check == check {
			return f
		}
	}
	t.Fatalf("no %s finding; findings=%+v", check, findings)
	return DoctorFinding{}
}

func hasCheck(findings []DoctorFinding, check string) bool {
	for _, f := range findings {
		if f.Check == check {
			return true
		}
	}
	return false
}

// A materialize creates its revision directory before it records the registry
// entry. A walk between those steps calls the new install retained. Waiting
// for the writer is only half of it: the registry the walk compares against
// must be the one the writer left, not the one Doctor read on its way in.
func TestDoctor_OrphanCacheDir_ReadsTheRegistryAMaterializeLeftBehind(t *testing.T) {
	m := NewManager(t.TempDir())
	dir := m.pluginCacheDir("acme", "widget", "deadbeef")
	if err := SaveRegistry(m.registryPath(), Registry{Plugins: map[string][]InstallEntry{}}); err != nil {
		t.Fatal(err)
	}

	release, err := acquireLock(context.Background(), m.lockPath(), time.Second)
	if err != nil {
		t.Fatalf("materialize acquire: %v", err)
	}
	// The window a materialize leaves open: the directory is on disk and the
	// registry does not name it yet.
	writePlugin(t, dir, "widget", nil)

	type report struct {
		findings []DoctorFinding
		err      error
	}
	reports := make(chan report, 1)
	waiting := signalFirstLockWait(t)
	go func() {
		findings, doctorErr := m.Doctor()
		reports <- report{findings, doctorErr}
	}()

	// The walk must wait until the writer has recorded its registry entry.
	awaitLockWait(t, waiting)
	saveErr := SaveRegistry(m.registryPath(), Registry{Plugins: map[string][]InstallEntry{
		"widget@acme": {{InstallPath: dir, Version: "1.0.0", Enabled: true, Source: Source{Kind: SourceGitHub, Repo: "acme/widget"}}},
	}})
	release()
	if saveErr != nil {
		t.Fatal(saveErr)
	}

	got := <-reports
	if got.err != nil {
		t.Fatalf("Doctor: %v", got.err)
	}
	if hasCheck(got.findings, checkRetainedCacheRevision) {
		t.Errorf("a materialize in flight was reported as an orphan: %+v", got.findings)
	}
}

// A writer that holds the store lock for longer than the walk is willing to
// wait is exactly the writer whose half-finished work the walk would
// misreport, so the report says the check was skipped rather than guessing at
// it.
func TestDoctor_OrphanCacheDir_ReportsAHeldStoreLockInsteadOfGuessing(t *testing.T) {
	m := NewManager(t.TempDir())
	dir := m.pluginCacheDir("acme", "widget", "deadbeef")
	writePlugin(t, dir, "widget", nil)
	if err := SaveRegistry(m.registryPath(), Registry{Plugins: map[string][]InstallEntry{}}); err != nil {
		t.Fatal(err)
	}

	release, err := acquireLock(context.Background(), m.lockPath(), time.Second)
	if err != nil {
		t.Fatalf("writer acquire: %v", err)
	}
	defer release()

	findings, err := m.Doctor()
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if hasCheck(findings, checkRetainedCacheRevision) {
		t.Errorf("orphan claimed while a writer holds the store lock: %+v", findings)
	}
	f := findCheck(t, findings, checkOrphanScanSkipped)
	if f.Level != LevelWarn {
		t.Errorf("skipped check level = %s, want %s", f.Level, LevelWarn)
	}
	if f.Remediation == "" {
		t.Error("skipped check has no remediation")
	}
}

// storeTree is every path under root, relative and sorted: what a read-only
// verb has to hand back untouched.
func storeTree(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		paths = append(paths, rel)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(paths)
	return paths
}

// The store lock is a file the writers create, so waiting on it the way they
// take it would leave one behind in a store that has never had a writer —
// a mutation from the one verb that promises to make none. Such a store also
// has nobody to wait for, so the walk still answers.
func TestDoctor_OrphanCacheDir_LeavesAStoreWithNoLockFileAlone(t *testing.T) {
	m := NewManager(t.TempDir())
	orphan := m.pluginCacheDir("acme", "widget", "deadbeef")
	writePlugin(t, orphan, "widget", nil)
	if err := SaveRegistry(m.registryPath(), Registry{Plugins: map[string][]InstallEntry{}}); err != nil {
		t.Fatal(err)
	}
	before := storeTree(t, m.Root)

	findings, err := m.Doctor()
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if f := findCheck(t, findings, checkRetainedCacheRevision); f.Level != LevelOK || f.Category != catRegistry || f.Remediation != "" {
		t.Errorf("retained cache finding = %+v, want OK/registry without remediation", f)
	}
	if _, statErr := os.Stat(m.lockPath()); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("Doctor created the store lock %s (stat err = %v)", m.lockPath(), statErr)
	}
	if after := storeTree(t, m.Root); !slices.Equal(before, after) {
		t.Errorf("Doctor changed the store\nbefore = %v\nafter  = %v", before, after)
	}
}

// makeMarketplaceRepoDirNoGit builds a marketplace.json without git — for
// directory-source tests where no clone/pull semantics apply.
func makeMarketplaceRepoDirNoGit(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "mkt-"+name)
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	mj := `{"name":"` + name + `","owner":{"name":"o"},"plugins":[]}`
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"), []byte(mj), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A store root that is there but cannot be probed (a file where the directory
// belongs, a path below a file, a directory nothing can be created in) is a
// FAIL finding that names the check, and the probe leaves nothing behind.
func TestDoctor_StoreRootThatCannotBeProbedIsReportedNotWritable(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name       string
		root       func(t *testing.T) string
		wantExists bool
	}{
		{"the root is a file", func(*testing.T) string { return file }, true},
		{"the root is below a file", func(*testing.T) string { return filepath.Join(file, "store") }, false},
		{"the root cannot be written", func(t *testing.T) string {
			testperm.RequireUnwritableDirEnforced(t)
			root := filepath.Join(t.TempDir(), "store")
			if err := os.Mkdir(root, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
			return root
		}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := test.root(t)
			m := &Manager{Root: root, Stderr: io.Discard}

			exists, err := m.checkStoreWritable()
			if err == nil || exists != test.wantExists {
				t.Fatalf("checkStoreWritable = %v, %v; want an error and exists = %v", exists, err, test.wantExists)
			}
			env := m.doctorEnvironment()
			if len(env) != 2 || env[1].Level != LevelFail || env[1].Category != catEnvironment || env[1].Check != checkStoreRootNotWritable {
				t.Fatalf("environment findings = %+v, want the probe failure as a FAIL", env)
			}
			if env[1].Remediation == "" {
				t.Error("the probe failure has no remediation")
			}
			if info, statErr := os.Stat(root); statErr == nil && info.IsDir() {
				if entries, readErr := os.ReadDir(root); readErr != nil || len(entries) != 0 {
					t.Errorf("the probe left %v behind (%v)", entries, readErr)
				}
			}
		})
	}
}

// probeFile stands in for the temp file the writability probe creates.
type probeFile struct {
	name     string
	closeErr error
}

func (f probeFile) Name() string { return f.name }
func (f probeFile) Close() error { return f.closeErr }

// A probe file that cannot be closed, or cannot be removed once closed, means
// the store cannot be written cleanly: no real directory fails at that step
// right after creating the file, so doctorCreateTemp hands back one that does.
func TestDoctor_ProbeThatCannotBeClosedOrRemovedIsReportedNotWritable(t *testing.T) {
	root := t.TempDir()
	m := &Manager{Root: root, Stderr: io.Discard}
	fault := errors.New("close refused")
	orig := doctorCreateTemp
	t.Cleanup(func() { doctorCreateTemp = orig }) // package-wide seam: keep this test serial.

	doctorCreateTemp = func(string, string) (doctorTempFile, error) {
		return probeFile{name: filepath.Join(root, "probe"), closeErr: fault}, nil
	}
	if exists, err := m.checkStoreWritable(); !exists || !errors.Is(err, fault) {
		t.Fatalf("close failure: checkStoreWritable = %v, %v; want the close error", exists, err)
	}

	doctorCreateTemp = func(string, string) (doctorTempFile, error) {
		return probeFile{name: filepath.Join(root, "already-gone")}, nil
	}
	if exists, err := m.checkStoreWritable(); !exists || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("remove failure: checkStoreWritable = %v, %v; want the removal error", exists, err)
	}
}

// Doctor is the read-only report, and an unusable store root is the
// environment problem that explains every other check failing. It is reported
// the way Doctor reports the rest of the environment — a FAIL finding, not an
// error — and reported without touching the working directory: the writability
// probe used to create its temp file under a relative root such as ".", which
// is a write from the one verb that promises not to make any.
func TestDoctor_ReportsARootThatIsNotResolvedWithoutWriting(t *testing.T) {
	tests := []struct {
		name    string
		root    string
		wantErr error
	}{
		{"no root could be resolved", "", errStoreRootUnset},
		{"the root is the working directory", ".", errStoreRootNotAbsolute},
		{"the root names a relative directory", "store", errStoreRootNotAbsolute},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cwd := t.TempDir()
			t.Chdir(cwd)
			plantAmbientStore(t, cwd)
			before := dirNames(t, cwd)
			// The probe removes its temp file, so the directory listing alone
			// would not notice it. Watch the seam instead.
			origCreateTemp := doctorCreateTemp
			t.Cleanup(func() { doctorCreateTemp = origCreateTemp })
			probed := ""
			doctorCreateTemp = func(dir, pattern string) (doctorTempFile, error) {
				probed = dir
				return origCreateTemp(dir, pattern)
			}

			// git does not live under the store root, so its availability is
			// still worth reporting — and is still really checked, which a
			// stub that disagrees with this machine is what proves.
			origGitAvailable := doctorGitAvailable
			t.Cleanup(func() { doctorGitAvailable = origGitAvailable })
			doctorGitAvailable = func() bool { return false }

			m := &Manager{Root: test.root, Stderr: io.Discard}
			findings, err := m.Doctor()
			if err != nil {
				t.Fatalf("Doctor error = %v, want the root reported as a finding", err)
			}
			if len(findings) != 2 {
				t.Fatalf("findings = %+v, want the git finding and the unusable-root finding", findings)
			}
			git := findings[0]
			if git.Level != LevelWarn || git.Category != catEnvironment || git.Check != checkGitMissing {
				t.Errorf("first finding = %+v, want git availability reported despite the root", git)
			}
			got := findings[1]
			if got.Level != LevelFail || got.Category != catEnvironment || got.Check != checkStoreUnusable {
				t.Errorf("finding = %+v, want an unusable-store FAIL under %q", got, catEnvironment)
			}
			if rootErr := m.storeRootError(); !errors.Is(rootErr, test.wantErr) {
				t.Errorf("store root error = %v, want %v", rootErr, test.wantErr)
			}
			if got.Remediation == "" {
				t.Error("finding has no remediation")
			}
			// The probe refuses on its own too, so a caller that reaches it
			// directly cannot write into the working directory either.
			if exists, probeErr := m.checkStoreWritable(); probeErr == nil || exists {
				t.Errorf("checkStoreWritable = %v, %v; want a refusal that probes nothing", exists, probeErr)
			}
			if probed != "" {
				t.Errorf("the writability probe created a file under %q", probed)
			}
			if after := dirNames(t, cwd); !slices.Equal(before, after) {
				t.Errorf("working directory went from %v to %v; Doctor wrote to it", before, after)
			}
		})
	}
}

// dirNames is the sorted contents of dir, for asserting that a call left it
// exactly as it found it.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

// Upgrade all and the auto-upgrade sweep take a relative plugin in a
// directory marketplace without error: it is served from the marketplace's
// own folder (stagePlugin returns before any fetch), so its upgrade is a
// no-op and the sweep reports nothing.
func TestUpgrade_RelSourceInADirectoryMarketplaceIsANoOp(t *testing.T) {
	dir := makeDirectoryMarketplace(t, "local", "widget")
	m := NewManager(t.TempDir())
	mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceDirectory, Path: dir})
	if _, err := m.Install(context.Background(), "widget", "local"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if err := m.SetAutoUpgrade(context.Background(), "widget", "local", true); err != nil {
		t.Fatalf("SetAutoUpgrade: %v", err)
	}
	if _, err := m.UpdateAll(context.Background()); err != nil {
		t.Fatalf("UpdateAll: %v", err)
	}
	if upgraded, err := m.UpdateAutoUpgrade(context.Background()); err != nil || len(upgraded) != 0 {
		t.Fatalf("UpdateAutoUpgrade = %+v (%v), want a no-op", upgraded, err)
	}
}

func TestDoctorRetainedNestedLegacyRevisions(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Stderr = io.Discard
	trees := plantMigrationRevisions(t, m, "a/b", "widget")
	if _, err := m.ListMarketplaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	findings, err := m.Doctor()
	if err != nil {
		t.Fatal(err)
	}
	var retained []DoctorFinding
	for _, finding := range findings {
		if finding.Check == checkRetainedCacheRevision {
			if finding.Level != LevelOK || finding.Category != catRegistry || finding.Remediation != "" {
				t.Fatalf("retained finding = %+v", finding)
			}
			retained = append(retained, finding)
		}
	}
	if len(retained) != 2 {
		t.Fatalf("retained revision count = %d, want 2 superseded siblings, findings: %+v", len(retained), retained)
	}
	paths := map[string]bool{}
	for _, finding := range retained {
		paths[finding.Path] = true
	}
	if !paths[trees[0].path] || !paths[trees[1].path] || paths[trees[2].path] {
		t.Fatalf("retained paths = %v, want only superseded siblings", paths)
	}
	for _, tree := range trees {
		assertMigrationTree(t, tree)
	}
}

// A published root is a package with either supported manifest. Its own
// bundled packages are resources, not separate retained cache revisions.
func TestDoctorRetainedSupportedManifestFormats(t *testing.T) {
	for _, layout := range []struct {
		name        string
		marketplace string
	}{
		{name: "ordinary", marketplace: "acme"},
		{name: "nested", marketplace: filepath.Join("a", "b")},
	} {
		for _, format := range []struct {
			name      string
			manifest  string
			companion string
		}{
			{name: "codex", manifest: ".codex-plugin", companion: ".claude-plugin"},
			{name: "claude", manifest: ".claude-plugin", companion: ".codex-plugin"},
		} {
			t.Run(layout.name+"/"+format.name, func(t *testing.T) {
				m := NewManager(t.TempDir())
				m.Stderr = io.Discard
				parent := filepath.Join(m.cacheDir(), layout.marketplace, "widget")
				retained := filepath.Join(parent, "superseded")
				selected := filepath.Join(parent, "current")
				writeManifest := func(dir, flavor string) {
					t.Helper()
					manifestDir := filepath.Join(dir, flavor)
					if err := os.MkdirAll(manifestDir, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(manifestDir, "plugin.json"), []byte(`{"name":"widget","version":"1.0.0"}`), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				writeManifest(retained, format.manifest)
				writeManifest(selected, format.manifest)
				companion := filepath.Join(retained, "resources", "companion")
				writeManifest(companion, format.companion)
				wantPaths := map[string]bool{retained: true}
				if format.name == "codex" {
					codexOnly := filepath.Join(parent, "codex-only")
					writeManifest(codexOnly, ".codex-plugin")
					wantPaths[codexOnly] = true
				}
				if err := SaveRegistry(m.registryPath(), Registry{Plugins: map[string][]InstallEntry{
					"widget@acme": {{InstallPath: selected, Version: "1.0.0", Enabled: true, Source: Source{Kind: SourceDirectory, Path: selected}}},
				}}); err != nil {
					t.Fatal(err)
				}

				findings, err := m.Doctor()
				if err != nil {
					t.Fatal(err)
				}
				var retainedFindings []DoctorFinding
				for _, finding := range findings {
					if finding.Check == checkRetainedCacheRevision {
						retainedFindings = append(retainedFindings, finding)
					}
				}
				if len(retainedFindings) != len(wantPaths) {
					t.Fatalf("retained revisions = %+v, want paths %v", retainedFindings, wantPaths)
				}
				for _, got := range retainedFindings {
					if !wantPaths[got.Path] || got.Level != LevelOK || got.Category != catRegistry ||
						got.Check != checkRetainedCacheRevision || got.Remediation != "" {
						t.Fatalf("retained finding = %+v, want paths %v with OK registry check and no remediation", got, wantPaths)
					}
					delete(wantPaths, got.Path)
				}
				if len(wantPaths) != 0 {
					t.Fatalf("missing retained paths: %v", wantPaths)
				}
			})
		}
	}
}

func TestRenderDoctorFindingsExactReport(t *testing.T) {
	tests := []struct {
		name     string
		findings []DoctorFinding
		want     string
	}{
		{
			name: "empty",
			want: "0 OK, 0 WARN, 0 FAIL\n",
		},
		{
			name: "counts grouping order and remediation",
			findings: []DoctorFinding{
				{Level: LevelOK, Category: "registry", Message: "registry ok"},
				{Level: LevelWarn, Category: "marketplace", Message: "marketplace stale", Remediation: "run refresh"},
				{Level: LevelFail, Category: "marketplace", Message: "marketplace broken"},
				{Level: LevelOK, Category: "component", Message: "component ok"},
				{Level: LevelWarn, Category: "registry", Message: "registry warn"},
			},
			want: "2 OK, 2 WARN, 1 FAIL\n" +
				"\n[registry]\n" +
				"  OK   registry ok\n" +
				"  WARN registry warn\n" +
				"\n[marketplace]\n" +
				"  WARN marketplace stale\n" +
				"       -> run refresh\n" +
				"  FAIL marketplace broken\n" +
				"\n[component]\n" +
				"  OK   component ok\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RenderDoctorFindings(tc.findings); got != tc.want {
				t.Fatalf("RenderDoctorFindings() = %q, want %q", got, tc.want)
			}
		})
	}
}

// A registry key whose entry list is empty names nothing installed, so the
// check passes over it: the findings are those of a store with no plugins.
func TestDoctor_PassesOverAnEntryWithNoInstalls(t *testing.T) {
	m := NewManager(t.TempDir())
	if err := SaveRegistry(m.registryPath(), Registry{Plugins: map[string][]InstallEntry{}}); err != nil {
		t.Fatal(err)
	}
	want, err := m.Doctor()
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if err := SaveRegistry(m.registryPath(), Registry{Plugins: map[string][]InstallEntry{"empty@acme": {}}}); err != nil {
		t.Fatal(err)
	}

	got, err := m.Doctor()
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("findings with an empty entry = %+v, want %+v", got, want)
	}
}

// saveDoctorRegistry writes plugins as m's installed_plugins.json.
func saveDoctorRegistry(t *testing.T, m *Manager, plugins map[string][]InstallEntry) {
	t.Helper()
	if err := SaveRegistry(m.registryPath(), Registry{Plugins: plugins}); err != nil {
		t.Fatal(err)
	}
}

// doctorPluginStore builds a store holding one enabled or disabled widget
// install whose source is derived from its install directory.
func doctorPluginStore(t *testing.T, version string, enabled bool, src func(dir string) Source, extras map[string]string) *Manager {
	t.Helper()
	m := NewManager(t.TempDir())
	dir := filepath.Join(t.TempDir(), "widget")
	writePlugin(t, dir, "widget", extras)
	saveDoctorRegistry(t, m, map[string][]InstallEntry{
		"widget@acme": {{InstallPath: dir, Version: version, Enabled: enabled, Source: src(dir)}},
	})
	return m
}

// doctorCheckCase is one doctor check against one store state. setup returns
// an optional verify closure for assertions that need fixture state taken
// before Doctor runs. wantCheck selects a finding by its Check; wantMessage
// selects one by a message substring when no check is named.
type doctorCheckCase struct {
	name                    string
	setup                   func(t *testing.T) (m *Manager, verify func(t *testing.T, findings []DoctorFinding))
	run                     func(m *Manager) ([]DoctorFinding, error)
	wantCheck, wantMessage  string
	wantLevel, wantCategory string
	wantRemediation         bool
	wantNoRemediation       bool
	wantMessageParts        []string
	absent                  []string
}

// TestDoctorChecks covers Doctor's per-check findings, each in its own row.
func TestDoctorChecks(t *testing.T) {
	dirSource := func(dir string) Source { return Source{Kind: SourceDirectory, Path: dir} }
	cases := []doctorCheckCase{
		{
			name: "orphan-entry-missing-install-path",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				saveDoctorRegistry(t, m, map[string][]InstallEntry{
					"widget@acme": {{InstallPath: filepath.Join(m.Root, "nowhere"), Version: "1.0.0", Enabled: true, Source: Source{Kind: SourceDirectory, Path: "/nowhere"}}},
				})
				return m, nil
			},
			wantCheck: checkInstallPathInaccessible, wantLevel: LevelFail, wantRemediation: true, wantMessageParts: []string{"widget@acme"},
		},
		{
			name: "orphan-entry-not-a-directory",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				filePath := filepath.Join(m.Root, "not-a-dir")
				if err := os.MkdirAll(m.Root, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				saveDoctorRegistry(t, m, map[string][]InstallEntry{
					"widget@acme": {{InstallPath: filePath, Version: "1.0.0", Enabled: true, Source: Source{Kind: SourceDirectory, Path: filePath}}},
				})
				return m, nil
			},
			wantCheck: checkInstallPathNotDir, wantLevel: LevelFail,
		},
		{
			name: "retained-cache-revision",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				writePlugin(t, m.pluginCacheDir("acme", "widget", "deadbeef"), "widget", nil)
				saveDoctorRegistry(t, m, map[string][]InstallEntry{})
				return m, nil
			},
			wantCheck: checkRetainedCacheRevision, wantLevel: LevelOK, wantCategory: catRegistry, wantNoRemediation: true,
		},
		{
			name: "referenced-cache-dir-not-retained",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				dir := m.pluginCacheDir("acme", "widget", "deadbeef")
				writePlugin(t, dir, "widget", nil)
				saveDoctorRegistry(t, m, map[string][]InstallEntry{
					"widget@acme": {{InstallPath: dir, Version: "1.0.0", Enabled: true, Source: Source{Kind: SourceDirectory, Path: dir}}},
				})
				return m, nil
			},
			absent: []string{checkRetainedCacheRevision},
		},
		{
			name: "version-mismatch-warns",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				return doctorPluginStore(t, "0.9.0", true, dirSource, nil), nil
			},
			wantCheck: checkVersionMismatch, wantLevel: LevelWarn, wantRemediation: true, wantMessageParts: []string{"0.9.0", "1.0.0"},
		},
		{
			name: "version-match-no-warning",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				return doctorPluginStore(t, "1.0.0", true, dirSource, nil), nil
			},
			absent: []string{checkVersionMismatch},
		},
		{
			name: "version-mismatch-git-source-remediation",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				return doctorPluginStore(t, "0.9.0", true, func(string) Source {
					return Source{Kind: SourceURL, URL: "https://example.com/widget.git"}
				}, nil), nil
			},
			wantCheck: checkVersionMismatch,
			wantLevel: LevelWarn, wantRemediation: true,
		},
		{
			name: "broken-component-fails-validation",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				return doctorPluginStore(t, "1.0.0", true, dirSource, map[string]string{"agents/broken.md": "no frontmatter here"}), nil
			},
			wantCheck: checkComponentInvalid, wantLevel: LevelFail, wantCategory: "component",
		},
		{
			name: "disabled-broken-plugin-skips-component-check",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				return doctorPluginStore(t, "1.0.0", false, dirSource, map[string]string{"agents/broken.md": "no frontmatter here"}), nil
			},
			absent: []string{checkComponentInvalid, checkComponentLoads},
		},
		{
			name: "auto-upgrade-on-directory-source-warns",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				dir := filepath.Join(t.TempDir(), "widget")
				writePlugin(t, dir, "widget", nil)
				saveDoctorRegistry(t, m, map[string][]InstallEntry{
					"widget@acme": {{InstallPath: dir, Version: "1.0.0", Enabled: true, AutoUpgrade: true, Source: Source{Kind: SourceDirectory, Path: dir}}},
				})
				return m, nil
			},
			wantCheck: checkAutoUpgradeInPlace, wantLevel: LevelWarn, wantCategory: "autoupgrade",
		},
		{
			name: "auto-upgrade-on-rel-source-no-warning",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				dir := filepath.Join(t.TempDir(), "widget")
				writePlugin(t, dir, "widget", nil)
				saveDoctorRegistry(t, m, map[string][]InstallEntry{
					"widget@acme": {{InstallPath: dir, Version: "1.0.0", Enabled: true, AutoUpgrade: true, Source: Source{Kind: SourceDirectory, Path: "./plugins/widget", Rel: true}}},
				})
				return m, nil
			},
			absent: []string{checkAutoUpgradeInPlace},
		},
		{
			name: "auto-upgrade-on-git-source-no-warning",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				dir := filepath.Join(t.TempDir(), "widget")
				writePlugin(t, dir, "widget", nil)
				saveDoctorRegistry(t, m, map[string][]InstallEntry{
					"widget@acme": {{InstallPath: dir, Version: "1.0.0", Enabled: true, AutoUpgrade: true, Source: Source{Kind: SourceURL, URL: "https://example.com/widget.git"}}},
				})
				return m, nil
			},
			absent: []string{checkAutoUpgradeInPlace},
		},
		{
			name: "marketplace-missing-clone",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				loc := filepath.Join(m.Root, "marketplaces", "acme")
				if err := m.saveMarketplaces(Marketplaces{"acme": {Source: Source{Kind: SourceURL, URL: "https://example.com/acme.git"}, InstallLocation: loc, LastUpdated: time.Now()}}); err != nil {
					t.Fatal(err)
				}
				return m, nil
			},
			wantMessage: "acme", wantLevel: LevelFail, wantCategory: "marketplace",
		},
		{
			name: "marketplace-bad-json",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				dir := t.TempDir() // exists, but has no .claude-plugin/marketplace.json
				if err := m.saveMarketplaces(Marketplaces{"local": {Source: Source{Kind: SourceDirectory, Path: dir}, InstallLocation: dir, LastUpdated: time.Now()}}); err != nil {
					t.Fatal(err)
				}
				return m, nil
			},
			wantCheck: checkMarketplaceCatalogInvalid, wantLevel: LevelFail,
		},
		{
			name: "marketplace-seeded-pointer-ok",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				if err := m.saveMarketplaces(Marketplaces{"acme": {Source: Source{Kind: SourceGitHub, Repo: "acme/plugins"}}}); err != nil {
					t.Fatal(err)
				}
				return m, nil
			},
			wantCheck: checkMarketplaceUnfetched, wantMessage: "acme", wantLevel: LevelOK,
		},
		{
			name: "marketplace-not-a-git-repo",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				skipWithoutGit(t)
				m := NewManager(t.TempDir())
				dir := t.TempDir() // a real directory, but never `git init`-ed
				if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "marketplace.json"),
					[]byte(`{"name":"acme","owner":{"name":"o"},"plugins":[]}`), 0o644); err != nil {
					t.Fatal(err)
				}
				if err := m.saveMarketplaces(Marketplaces{"acme": {Source: Source{Kind: SourceURL, URL: "https://example.com/acme.git"}, InstallLocation: dir, LastUpdated: time.Now()}}); err != nil {
					t.Fatal(err)
				}
				return m, nil
			},
			wantCheck: checkMarketplaceNotGitRepo, wantLevel: LevelFail,
		},
		{
			name: "marketplace-stale-warns",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				skipWithoutGit(t)
				src := makeMarketplaceRepo(t, "acme")
				m := NewManager(t.TempDir())
				mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceURL, URL: src})
				mk, err := m.loadMarketplaces()
				if err != nil {
					t.Fatal(err)
				}
				ref := mk["acme"]
				ref.LastUpdated = time.Now().Add(-60 * 24 * time.Hour)
				mk["acme"] = ref
				if err := m.saveMarketplaces(mk); err != nil {
					t.Fatal(err)
				}
				return m, nil
			},
			wantMessage: "acme", wantCheck: checkMarketplaceStale, wantLevel: LevelWarn,
		},
		{
			name: "marketplace-healthy-directory-source",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				dir := makeMarketplaceRepoDirNoGit(t, "acme")
				if err := m.saveMarketplaces(Marketplaces{"acme": {Source: Source{Kind: SourceDirectory, Path: dir}, InstallLocation: dir, LastUpdated: time.Now().Add(-999 * 24 * time.Hour)}}); err != nil {
					t.Fatal(err)
				}
				return m, nil
			},
			wantMessage: "acme", wantLevel: LevelOK,
		},
		{
			name: "marketplace-under-refused-name-is-pending-rename",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				m.Stderr = io.Discard
				plantLegacyMarketplace(t, m, "foo@bar", "widget")
				before := readStoreFile(t, m.marketplacesFile())
				return m, func(t *testing.T, findings []DoctorFinding) {
					var about []DoctorFinding
					for _, f := range findings {
						if f.Category == catMarketplace && strings.HasPrefix(f.Message, "foo@bar:") {
							about = append(about, f)
						}
					}
					if len(about) != 1 {
						t.Fatalf("marketplace findings about foo@bar = %+v, want exactly the pending rename", about)
					}
					f := about[0]
					if f.Level != LevelWarn {
						t.Errorf("level = %s, want %s; finding=%+v", f.Level, LevelWarn, f)
					}
					if f.Check != checkMarketplacePendingRename {
						t.Errorf("finding = %+v, want the pending rename", f)
					}
					if !strings.Contains(f.Remediation, "evener plugin marketplace list") {
						t.Errorf("remediation = %q, want it to point at a listing, which renames", f.Remediation)
					}
					if got := readStoreFile(t, m.marketplacesFile()); got != before {
						t.Fatalf("Doctor changed %s:\n%s", marketplacesFileName, got)
					}
				}
			},
		},
		{
			name: "marketplace-pending-rename-long-name",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				m.Stderr = io.Discard
				name := strings.Repeat("a", 300)
				for _, dir := range []string{m.marketplacesDir(), m.cacheDir()} {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := m.saveMarketplaces(Marketplaces{name: {
					Source:      Source{Kind: SourceURL, URL: "https://example.invalid/x.git"},
					LastUpdated: time.Date(2031, 4, 1, 0, 0, 0, 0, time.UTC),
				}}); err != nil {
					t.Fatal(err)
				}
				return m, nil
			},
			wantCheck: checkMarketplacePendingRename,
		},
		{
			name: "environment-writable",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				return m, func(t *testing.T, findings []DoctorFinding) {
					wantGitLevel, wantGitCheck := LevelWarn, checkGitMissing
					if gitAvailable() {
						wantGitLevel, wantGitCheck = LevelOK, checkGitAvailable
					}
					g := findCheck(t, findings, wantGitCheck)
					if g.Level != wantGitLevel {
						t.Errorf("git environment finding level = %s, want %s", g.Level, wantGitLevel)
					}
				}
			},
			wantCheck: checkStoreRootWritable, wantLevel: LevelOK,
		},
		{
			name: "store-root-not-yet-created",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				root := filepath.Join(t.TempDir(), "nope", "plugins")
				return NewManager(root), func(t *testing.T, findings []DoctorFinding) {
					if _, statErr := os.Stat(root); !errors.Is(statErr, fs.ErrNotExist) {
						t.Fatalf("Doctor must not create the store root %s (stat err = %v)", root, statErr)
					}
					for _, f := range findings {
						if f.Category == catEnvironment && f.Level == LevelFail {
							t.Errorf("a not-yet-created store root must not FAIL: %+v", f)
						}
					}
				}
			},
		},
		{
			name: "cache-unreadable",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				if err := os.MkdirAll(m.Root, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(m.cacheDir(), []byte("not a directory"), 0o600); err != nil {
					t.Fatal(err)
				}
				cache := snapshotMigrationTree(t, m.cacheDir())
				return m, func(t *testing.T, _ []DoctorFinding) { assertMigrationTree(t, cache) }
			},
			wantCheck: checkCacheUnreadable, wantLevel: LevelFail, wantCategory: catRegistry,
		},
		{
			name: "orphan-scan-registry-unreadable",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				m := NewManager(t.TempDir())
				writePlugin(t, m.pluginCacheDir("acme", "widget", "deadbeef"), "widget", nil)
				if err := os.WriteFile(m.registryPath(), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
				return m, func(t *testing.T, findings []DoctorFinding) {
					if len(findings) != 1 || findings[0].Level != LevelFail || findings[0].Check != checkOrphanScanRegistryUnreadable {
						t.Fatalf("findings = %+v, want the one registry FAIL", findings)
					}
				}
			},
			run:       func(m *Manager) ([]DoctorFinding, error) { return m.doctorOrphanCacheDirs(), nil },
			wantCheck: checkOrphanScanRegistryUnreadable, wantLevel: LevelFail,
		},
		{
			name: "orphan-scan-skips-unreadable-directories",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				testperm.RequireUnreadablePathEnforced(t)
				m := NewManager(t.TempDir())
				orphan := m.pluginCacheDir("acme", "widget", "deadbeef")
				writePlugin(t, orphan, "widget", nil)
				saveDoctorRegistry(t, m, map[string][]InstallEntry{})
				for _, sealed := range []string{
					filepath.Join(m.cacheDir(), "sealed-marketplace"),
					filepath.Join(m.cacheDir(), "acme", "sealed-plugin"),
				} {
					if err := os.MkdirAll(sealed, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(sealed, 0o000); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(sealed, 0o700) })
				}
				return m, func(t *testing.T, findings []DoctorFinding) {
					if len(findings) != 1 || findings[0].Check != checkRetainedCacheRevision || findings[0].Path != orphan {
						t.Fatalf("findings = %+v, want only the readable retained revision at %s", findings, orphan)
					}
				}
			},
			run:       func(m *Manager) ([]DoctorFinding, error) { return m.doctorOrphanCacheDirs(), nil },
			wantCheck: checkRetainedCacheRevision,
		},
		{
			name: "clean-store-has-no-fail-or-warn",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				return doctorPluginStore(t, "1.0.0", true, dirSource, nil), func(t *testing.T, findings []DoctorFinding) {
					for _, f := range findings {
						if f.Category == catEnvironment && f.Level == LevelWarn {
							continue // git-availability is a machine property, not a store defect
						}
						if f.Level == LevelWarn || f.Level == LevelFail {
							t.Errorf("clean store produced a non-OK finding: %+v", f)
						}
					}
				}
			},
		},
		{
			name: "rel-source-in-directory-marketplace-used-in-place",
			setup: func(t *testing.T) (*Manager, func(*testing.T, []DoctorFinding)) {
				dir := makeDirectoryMarketplace(t, "local", "widget")
				m := NewManager(t.TempDir())
				mustAddMarketplace(context.Background(), t, m, "", Source{Kind: SourceDirectory, Path: dir})
				if _, err := m.Install(context.Background(), "widget", "local"); err != nil {
					t.Fatalf("Install: %v", err)
				}
				if err := m.SetAutoUpgrade(context.Background(), "widget", "local", true); err != nil {
					t.Fatalf("SetAutoUpgrade: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, "plugins", "widget", ".claude-plugin", "plugin.json"), []byte(`{"name":"widget","version":"2.0.0"}`), 0o644); err != nil {
					t.Fatal(err)
				}
				return m, func(t *testing.T, findings []DoctorFinding) {
					if !hasCheck(findings, checkAutoUpgradeInPlace) {
						t.Errorf("no auto-upgrade warning for an in-place plugin; findings=%+v", findings)
					}
					ctx := context.Background()
					before, err := m.Upgrade(ctx, "widget", "local")
					if err != nil || before.Version != "1.0.0" || !before.AutoUpgrade {
						t.Fatalf("upgrade of local files = %+v, %v", before, err)
					}
					after, err := m.Install(ctx, "widget", "local")
					if err != nil || after.InstallPath != before.InstallPath || after.Version != "2.0.0" || !after.Enabled || after.AutoUpgrade {
						t.Fatalf("reinstall of local files = %+v, %v", after, err)
					}
				}
			},
			wantCheck: checkVersionMismatch,
			wantLevel: LevelWarn, wantRemediation: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, verify := tc.setup(t)
			run := tc.run
			if run == nil {
				run = func(m *Manager) ([]DoctorFinding, error) { return m.Doctor() }
			}
			findings, err := run(m)
			if err != nil {
				t.Fatalf("Doctor: %v", err)
			}
			if tc.wantCheck == "" && tc.wantMessage == "" && (tc.wantLevel != "" || tc.wantCategory != "" || tc.wantRemediation || tc.wantNoRemediation || len(tc.wantMessageParts) > 0) {
				t.Fatal("finding expectations need wantCheck or wantMessage")
			}
			if tc.wantCheck != "" || tc.wantMessage != "" {
				var f DoctorFinding
				if tc.wantCheck != "" {
					if tc.wantMessage != "" {
						f = findFindingWithCheck(t, findings, tc.wantCheck, tc.wantMessage)
					} else {
						f = findCheck(t, findings, tc.wantCheck)
					}
				} else {
					f = findFinding(t, findings, tc.wantMessage)
				}
				if tc.wantLevel != "" && f.Level != tc.wantLevel {
					t.Errorf("level = %s, want %s; finding=%+v", f.Level, tc.wantLevel, f)
				}
				if tc.wantCategory != "" && f.Category != tc.wantCategory {
					t.Errorf("category = %s, want %s; finding=%+v", f.Category, tc.wantCategory, f)
				}
				if tc.wantRemediation && f.Remediation == "" {
					t.Error("finding has no remediation")
				}
				if tc.wantNoRemediation && f.Remediation != "" {
					t.Errorf("finding = %+v, want no remediation", f)
				}
				for _, part := range tc.wantMessageParts {
					if !strings.Contains(f.Message, part) {
						t.Errorf("message = %q, want it to name %q", f.Message, part)
					}
				}
			}
			for _, check := range tc.absent {
				if hasCheck(findings, check) {
					t.Errorf("findings = %+v, want no %s finding", findings, check)
				}
			}
			if verify != nil {
				verify(t, findings)
			}
		})
	}
}

// TestDoctorCorruptStoreFileReturnsError covers both store bookkeeping files
// failing to parse.
func TestDoctorCorruptStoreFileReturnsError(t *testing.T) {
	for _, tc := range []struct{ name, file string }{
		{"registry", registryFileName},
		{"marketplaces", marketplacesFileName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(t.TempDir())
			if err := os.MkdirAll(m.Root, 0o755); err != nil {
				t.Fatal(err)
			}
			path, err := m.storePath(tc.file)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Doctor(); err == nil {
				t.Fatalf("Doctor should surface a corrupt %s as an error", tc.file)
			}
		})
	}
}

func TestDoctorMissingRevisionAfterUnchangedUpgrade(t *testing.T) {
	f := newPublishedRevisionFixture(t)
	m := f.manager
	ctx := context.Background()
	if err := os.Rename(f.entry.InstallPath, f.entry.InstallPath+".held"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Upgrade(ctx, "widget", "acme"); err != nil {
		t.Fatal(err)
	}
	findings, err := m.Doctor()
	if err != nil {
		t.Fatal(err)
	}
	if got := findCheck(t, findings, checkInstallPathInaccessible); got.Level != LevelFail {
		t.Fatalf("after unchanged upgrade: %+v", got)
	}
	if _, err := m.Install(ctx, "widget", "acme"); err != nil {
		t.Fatal(err)
	}
	findings, err = m.Doctor()
	if err != nil {
		t.Fatal(err)
	}
	if hasCheck(findings, checkInstallPathInaccessible) || !hasCheck(findings, checkComponentLoads) {
		t.Fatalf("after reinstall: %+v", findings)
	}
}
