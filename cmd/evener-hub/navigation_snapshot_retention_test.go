package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

// Retention pin for the snapshot wake's replay state.
//
// A completed wake settles on a navigation revision and retains what the next
// unchanged-revision wake needs to decide whether project identity drifted.
// That decision re-resolves working directories; it reads no other session
// row fact. Retaining the snapshot's []schema.SessionMeta for it keeps one
// 1736-byte value per past and remote thread row resident for the life of the
// wake — tens of megabytes on a hub that federates a large history — plus
// every pointer those values carry for the collector to trace.
//
// The fixture is hub-scale: thousands of past sessions over a few project
// directories. The measurement is the settled heap the gate still holds after
// the wake, not allocation totals, because both shapes allocate the rows
// during the wake; only what stays resident distinguishes them.
//
// Not parallel: it measures process-global heap statistics in a fresh
// re-executed test process, so other tests' goroutines and heap cannot land
// between the two readings.

const (
	// navigationWakeRetentionSessions is the fixture's past-session count. At
	// one schema.SessionMeta (1736 bytes) per row, the row-retaining gate
	// measures near 6.9 MB; the resolution projection holds a few dozen
	// directory strings.
	navigationWakeRetentionSessions = 4000
	// navigationWakeRetentionCeiling leaves room for the projection, the
	// resolved map and collector noise while staying far below one row per
	// session.
	navigationWakeRetentionCeiling = 1 << 20
	// navigationWakeRetentionChildEnv gates the re-executed measurement. Not
	// EVENER_*: hubtestenv.Redirect clears product variables and would make the
	// child re-exec itself forever.
	navigationWakeRetentionChildEnv = "HUB_PROBE_WAKE_RETENTION_CHILD"
)

// settledHubHeapAlloc returns the process heap after a full collection, with
// the collector run twice so finalizers and sweep debt cannot inflate the
// reading.
func settledHubHeapAlloc(t *testing.T) uint64 {
	t.Helper()
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

func TestSnapshotWakeGateRetainsOnlyProjectResolutionInputs(t *testing.T) {
	if os.Getenv(navigationWakeRetentionChildEnv) == "" {
		out, err := reexecSelf(t, "^TestSnapshotWakeGateRetainsOnlyProjectResolutionInputs$", navigationWakeRetentionChildEnv+"=1")
		if err != nil {
			t.Fatalf("isolated retention measurement failed: %v\n%s", err, out)
		}
		return
	}
	web := navigationScalingFixture(t, 0, navigationWakeRetentionSessions)
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "index.db")))
	watcher := hubcore.NewAttentionWatcher(func(appwire.AttentionChangedPayload) {})
	gate := &wakeRevisionGate{}
	runHubAttention(t.Context(), web, archive, watcher, gate)
	if !gate.completed {
		t.Fatal("wake did not complete; the fixture cannot pin the retained replay state")
	}

	withGate := settledHubHeapAlloc(t)
	runtime.KeepAlive(gate)
	gate = nil
	afterDrop := settledHubHeapAlloc(t)
	// The package's other tests share this process heap, and background
	// goroutines they started can allocate between the two readings. A heap
	// that grew after the gate dropped is that noise, not retention, so the
	// difference clamps at zero; the ceiling only has to separate kilobytes
	// of noise from the megabytes a row-retaining gate holds.
	retained := max(int64(withGate)-int64(afterDrop), 0)
	t.Logf("gate-retained heap across %d sessions: %d bytes (ceiling %d)",
		navigationWakeRetentionSessions, retained, navigationWakeRetentionCeiling)
	if retained > navigationWakeRetentionCeiling {
		t.Fatalf("wake gate retains %d bytes across %d sessions, ceiling %d: the replay state keeps per-session rows instead of the project-resolution inputs",
			retained, navigationWakeRetentionSessions, navigationWakeRetentionCeiling)
	}
}

// TestWakeGateReplayMatchesDirectProjectResolution is the equivalence oracle
// for the retained replay state: for every fixture shape, the wake's
// unchanged-revision decision must equal the decision the snapshot's own rows
// and live entries produce, before and after a filesystem change that moves
// project identity. The retained projection is the only thing between them.
func TestWakeGateReplayMatchesDirectProjectResolution(t *testing.T) {
	server, web := newHubRPCTestServerWithWeb(t, testWebConfig(t, hubcore.WebConfig{}))
	t.Cleanup(server.Close)
	projectDir := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	missingDir := func(t *testing.T) string {
		t.Helper()
		return filepath.Join(t.TempDir(), "not-created")
	}
	meta := func(id, dir string) schema.SessionMeta {
		m := schema.SessionMeta{ID: id}
		m.EnvInfo.WorkingDir = dir
		return m
	}
	live := func(id, dir string, project identifier.Project) hubcore.LiveEntry {
		return hubcore.LiveEntry{
			WorkingDir: dir,
			SessionID:  id,
			Project:    project,
		}
	}

	multiProject := []string{projectDir(t), projectDir(t), projectDir(t)}
	nestedProject := projectDir(t)
	archivedProject := projectDir(t)
	liveOnly := projectDir(t)
	carried := missingDir(t)
	worktreeRoot := projectDir(t)
	sharedPath := projectDir(t)
	missingShared := missingDir(t)

	tests := []struct {
		name               string
		metas              []schema.SessionMeta
		live               []hubcore.LiveEntry
		mutate             func(t *testing.T)
		immediateDrift     bool
		driftAfterMutation bool
	}{
		{
			name: "multi-project",
			metas: []schema.SessionMeta{
				meta("s-a", multiProject[0]),
				meta("s-b", multiProject[1]),
				meta("s-c", multiProject[2]),
			},
			mutate:             func(t *testing.T) { removeDir(t, multiProject[1]) },
			immediateDrift:     false,
			driftAfterMutation: true,
		},
		{
			name: "nested sessions and delegates",
			metas: []schema.SessionMeta{
				meta("root", nestedProject),
				{ID: "child", ParentSessionID: "root", IsSubagent: true, JobTreeRootSessionID: "root", EnvInfo: schema.EnvironmentInfo{WorkingDir: nestedProject}},
				{ID: "grandchild", ParentSessionID: "child", IsSubagent: true, JobTreeRootSessionID: "root", EnvInfo: schema.EnvironmentInfo{WorkingDir: nestedProject}},
			},
			mutate:             func(t *testing.T) { removeDir(t, nestedProject) },
			immediateDrift:     false,
			driftAfterMutation: true,
		},
		{
			// An archived project is an archive decision; the replay reads no
			// decision, so its rows are the whole fixture.
			name:               "archived project",
			metas:              []schema.SessionMeta{meta("s-archived", archivedProject)},
			mutate:             func(t *testing.T) { removeDir(t, archivedProject) },
			immediateDrift:     false,
			driftAfterMutation: true,
		},
		{
			name:               "live and past mix",
			metas:              []schema.SessionMeta{meta("s-past", multiProject[0])},
			live:               []hubcore.LiveEntry{live("s-live", liveOnly, identifier.Project{})},
			mutate:             func(t *testing.T) { removeDir(t, liveOnly) },
			immediateDrift:     true,
			driftAfterMutation: true,
		},
		{
			name:  "carried live identity",
			metas: []schema.SessionMeta{meta("s-elsewhere", missingDir(t))},
			live: []hubcore.LiveEntry{live("s-carried", carried, identifier.Project{
				ID: "pcarried-012345678", CanonicalPath: carried,
			})},
			// The carried identity answers without reading the filesystem, so
			// creating the path later must not move the resolution.
			mutate: func(t *testing.T) {
				if err := os.MkdirAll(filepath.Join(carried, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			immediateDrift:     false,
			driftAfterMutation: false,
		},
		{
			name: "worktree restore root",
			metas: []schema.SessionMeta{{
				ID:                  "s-worktree",
				EnvInfo:             schema.EnvironmentInfo{WorkingDir: multiProject[0]},
				WorktreePath:        multiProject[2],
				WorktreeRestoreRoot: worktreeRoot,
			}},
			mutate:             func(t *testing.T) { removeDir(t, worktreeRoot) },
			immediateDrift:     false,
			driftAfterMutation: true,
		},
		{
			name:  "metas win over a live carried identity",
			metas: []schema.SessionMeta{meta("s-shared", sharedPath)},
			live: []hubcore.LiveEntry{live("s-shared-live", sharedPath, identifier.Project{
				ID: "pc1-0123456789", CanonicalPath: sharedPath,
			})},
			mutate:             func(t *testing.T) { removeDir(t, sharedPath) },
			immediateDrift:     true,
			driftAfterMutation: true,
		},
		{
			// A path in metas that initially failed to resolve fell back to
			// the live carried identity; creating it later lets metas resolve
			// first and win, which must be detected immediately on the live tier.
			name:  "created meta path beats a carried live identity",
			metas: []schema.SessionMeta{meta("s-missing-shared", missingShared)},
			live: []hubcore.LiveEntry{live("s-missing-shared-live", missingShared, identifier.Project{
				ID: "pcarried-012345678", CanonicalPath: missingShared,
			})},
			mutate: func(t *testing.T) {
				if err := os.MkdirAll(filepath.Join(missingShared, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			immediateDrift:     true,
			driftAfterMutation: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			gate := &wakeRevisionGate{now: func() time.Time { return now }}
			resolved := web.cfg.ProjectMapCache.ResolveProjectMap(tt.metas, tt.live)
			gate.complete(navigationSourceRevision{}, navigationSnapshot{
				metas:            tt.metas,
				live:             tt.live,
				resolvedLive:     tt.live,
				resolvedProjects: resolved,
			})
			// The backstop retains the complete direct resolution, and the live
			// fast-path subset contains only entries from allInputs/allResolved.
			if !maps.Equal(gate.allResolved, resolved) {
				t.Fatalf("backstop resolved map = %v, want direct %v", gate.allResolved, resolved)
			}
			for path, project := range gate.liveResolved {
				if got, ok := resolved[path]; !ok || got != project {
					t.Fatalf("live resolved %q = %v (ok=%t), want %v", path, project, ok, got)
				}
			}
			for _, d := range gate.liveInputs.Dirs {
				if !slices.Contains(gate.allInputs.Dirs, d) {
					t.Fatalf("live dir %q missing from backstop allInputs.Dirs", d)
				}
			}
			// The oracle is the pre-slimming decision: resolve the captured
			// rows and live entries directly and compare them with the
			// resolution the completed wake recorded.
			direct := func() bool {
				return !maps.Equal(web.cfg.ProjectMapCache.ResolveProjectMap(tt.metas, tt.live), resolved)
			}
			check := func(label string, want bool) {
				t.Helper()
				if got := gate.replay(navigationSourceRevision{}, web); got != want {
					t.Fatalf("%s: replay = %t, want %t (direct resolution drift = %t)\nlive inputs: %+v\nall inputs: %+v\nwake resolution: %+v\nlive resolution: %+v\nall resolution: %+v\nfresh resolution: %+v",
						label, got, want, direct(),
						gate.liveInputs, gate.allInputs, resolved,
						web.cfg.ProjectMapCache.ResolveProjectMapInputs(gate.liveInputs),
						web.cfg.ProjectMapCache.ResolveProjectMapInputs(gate.allInputs),
						web.cfg.ProjectMapCache.ResolveProjectMap(tt.metas, tt.live))
				}
			}
			check("unchanged", true)
			tt.mutate(t)
			now = now.Add(snapshotInterval)
			check("after mutation on 5s tick", !tt.immediateDrift)
			now = now.Add(historicalProjectDriftInterval)
			check("after mutation on historical backstop", !tt.driftAfterMutation)
		})
	}
}

// TestNavigationCaptureSizesMetasOnce pins the capture's metas slice to the
// rows it reads. The past index's rows and the remote fetch's rows land at
// different points in the capture, so a slice sized for the past rows alone
// regrows once the remote rows arrive, copying every past row on every
// capture; the remote row count is known before the past rows are projected.
func TestNavigationCaptureSizesMetasOnce(t *testing.T) {
	const pastCount, remoteCount = 3, 4
	web, wantIDs := captureWithRemoteRows(t, pastCount, remoteCount)

	snapshot := web.navigationSnapshotInputs(t.Context())
	if got, want := len(snapshot.metas), pastCount+remoteCount; got != want {
		t.Fatalf("capture metas = %d rows, want %d (past %d + remote %d)", got, want, pastCount, remoteCount)
	}
	gotIDs := make([]string, 0, len(snapshot.metas))
	for _, meta := range snapshot.metas {
		gotIDs = append(gotIDs, meta.ID)
	}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("capture metas IDs = %v, want the past rows in index order followed by the remote rows %v", gotIDs, wantIDs)
	}
	if got := cap(snapshot.metas); got != len(snapshot.metas) {
		t.Fatalf("capture metas capacity = %d for %d rows: the remote appends regrew the slice sized for the past rows, copying every past row", got, len(snapshot.metas))
	}
}

// captureWithRemoteRows builds a hub whose past index holds pastCount rows and
// whose remote fetch holds remoteCount rows: the two-source shape whose metas
// slice must be sized once. It also returns the row IDs in capture order.
func captureWithRemoteRows(tb testing.TB, pastCount, remoteCount int) (*WebServer, []string) {
	tb.Helper()
	past := hubcore.NewPastIndex("")
	pastMetas := make([]schema.SessionMeta, 0, pastCount)
	wantIDs := make([]string, 0, pastCount+remoteCount)
	for range pastCount {
		id := mustSessionID(tb)
		pastMetas = append(pastMetas, schema.SessionMeta{ID: id})
	}
	past.SeedForTest(pastMetas)
	for _, entry := range past.All() {
		wantIDs = append(wantIDs, entry.Row().ID)
	}
	threads := make([]appwire.Thread, 0, remoteCount)
	for i := range remoteCount {
		ref := fmt.Sprintf("host-a:th_%d", i)
		threads = append(threads, appwire.Thread{
			ID:     fmt.Sprintf("th_%d", i),
			Source: "host-a",
			Evener: appwire.EvenerThread{Ref: ref},
		})
		wantIDs = append(wantIDs, ref)
	}
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest(threads, true), nil)
	return NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", Past: past, RemoteThreadCache: cache}), wantIDs
}

// BenchmarkNavigationCaptureRemoteRows measures the capture shape the sizing
// pin protects: a full past index merged with a remote source's rows, where a
// slice sized for the past rows alone copies all of them once per capture.
func BenchmarkNavigationCaptureRemoteRows(b *testing.B) {
	const pastCount, remoteCount = 5000, 5000
	web, _ := captureWithRemoteRows(b, pastCount, remoteCount)
	// One warm capture fills the shared metas projection, so the measurement
	// is the unchanged-generation merge a federated hub pays per tick.
	web.navigationSnapshotInputs(b.Context())
	b.ResetTimer()
	for range b.N {
		web.navigationSnapshotInputs(b.Context())
	}
}

// BenchmarkNavigationCaptureLiveHistory measures a capture against a past
// index at the size the live hub carries, with a federated source's rows
// merged in: the shape whose per-capture projection is tens of megabytes. One
// warm capture fills the shared projection first, so the measurement is the
// steady state a hub at an unchanged revision runs at.
func BenchmarkNavigationCaptureLiveHistory(b *testing.B) {
	const pastCount, remoteCount = 20648, 200
	web, _ := captureWithRemoteRows(b, pastCount, remoteCount)
	web.navigationSnapshotInputs(b.Context())
	b.ResetTimer()
	for b.Loop() {
		web.navigationSnapshotInputs(b.Context())
	}
}

// removeDir deletes a fixture project directory so a fresh resolution of its
// path fails where the recorded one succeeded.
func removeDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
}

// The hub-scale tree fixture below is 150 roots of 26 subagents: 3,900 session
// rows besides the roots, spread across 20 projects.
const (
	// navigationTreeAllocationBudgetBytes is the per-build byte ceiling. It is
	// an allocation bound, not a time bound: elapsed time measures the host and
	// its load, so a wall-clock ceiling cannot fail for the reason this test
	// exists, while allocated bytes are the work the build actually does.
	//
	// The measured cost is about 9.0 MB, and the spread across runs on a busy
	// host is under 0.1%, so the ceiling leaves room for the tree's output to
	// grow while still failing on a return of the per-row metadata value copies
	// (about 14.7 MB) or of a whole-title rune copy per row (about 27.7 MB).
	navigationTreeAllocationBudgetBytes = 12 << 20
	// navigationTreeAllocationBudgetAllocs is the per-build allocation count
	// ceiling. It catches per-row small allocations that a byte ceiling this
	// wide would not notice.
	navigationTreeAllocationBudgetAllocs = 8000
	// navigationTreeAllocationRuns is how many builds testing.AllocsPerRun
	// averages the count over.
	navigationTreeAllocationRuns = 5
)

// navigationTreeMetaFixture is the hub-scale session shape the sidebar tree is
// built from: many roots carrying prompt-derived titles, each with many
// subagents, spread across a few projects. It returns the metas and the project
// map a hub would have resolved for them at ingestion.
func navigationTreeMetaFixture(tb testing.TB) ([]schema.SessionMeta, map[string]identifier.Project, time.Time) {
	tb.Helper()
	const roots, subagentsPerRoot, projectsCount = 150, 26, 20
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	// A prompt-derived title runs past the sidebar's rune cap, as a real one
	// does; the cap is what a build has to cut, not carry.
	prompt := strings.Repeat("investigate the flaky navigation build and report ", 20)
	metas := make([]schema.SessionMeta, 0, roots*(subagentsPerRoot+1))
	for r := range roots {
		rootID := fmt.Sprintf("root-%04d", r)
		workingDir := fmt.Sprintf("/workspace/project-%d", r%projectsCount)
		build := func(id, parent string, subagent bool, i int) schema.SessionMeta {
			m := schema.SessionMeta{
				ID: id, ParentSessionID: parent, IsSubagent: subagent,
				OriginalPrompt: fmt.Sprintf("%s %d", prompt, i),
				CreatedAt:      now.Add(-time.Duration(i) * time.Minute),
				UpdatedAt:      now.Add(-time.Duration(i%7) * time.Minute),
			}
			m.EnvInfo.WorkingDir = workingDir
			return m
		}
		metas = append(metas, build(rootID, "", false, r))
		for s := range subagentsPerRoot {
			m := build(fmt.Sprintf("%s-sub-%03d", rootID, s), rootID, true, r+s)
			m.JobTreeRootSessionID = rootID
			metas = append(metas, m)
		}
	}
	projects := make(map[string]identifier.Project, projectsCount)
	for p := range projectsCount {
		path := fmt.Sprintf("/workspace/project-%d", p)
		projects[path] = identifier.Project{ID: fmt.Sprintf("project-%d", p), CanonicalPath: path}
	}
	return metas, projects, now
}

// TestNavigationTreeBuildStaysWithinAllocationBudget pins the hub-scale tree
// build's allocation cost, in bytes and in count. Neither number reads the
// clock: allocated bytes are the work the build actually does, and they
// reproduce run to run however busy the host is, whereas a ratio of elapsed
// times moves with the scheduler and cannot fail for the reason this test
// exists. testing.AllocsPerRun averages the count over several runs with
// GOMAXPROCS pinned, so another goroutine's allocations move the mean by a
// fraction of one run instead of by all of themselves.
func TestNavigationTreeBuildStaysWithinAllocationBudget(t *testing.T) {
	metas, projects, now := navigationTreeMetaFixture(t)
	// The fixture's rows must actually be in the tree, or the measurement could
	// pass by building nothing.
	if got, want := countTreeSessions(hubcore.BuildTreeAt(metas, nil, nil, now, projects)), 150; got != want {
		t.Fatalf("tree holds %d top-level rows, want %d", got, want)
	}
	// Every measurement is preceded by one unmeasured build: whatever a first
	// build allocates and a later one does not — lazily built package state,
	// sort scratch growing to its steady size — lands outside the window.
	measurement := testing.Benchmark(func(b *testing.B) {
		hubcore.BuildTreeAt(metas, nil, nil, now, projects)
		b.ReportAllocs()
		for b.Loop() {
			hubcore.BuildTreeAt(metas, nil, nil, now, projects)
		}
	})
	allocs := testing.AllocsPerRun(navigationTreeAllocationRuns, func() {
		hubcore.BuildTreeAt(metas, nil, nil, now, projects)
	})
	bytesPerBuild := measurement.AllocedBytesPerOp()
	t.Logf("hub-scale tree build: %d bytes and %.0f allocs per build, budgets %d bytes and %d allocs",
		bytesPerBuild, allocs, navigationTreeAllocationBudgetBytes, navigationTreeAllocationBudgetAllocs)
	if bytesPerBuild > navigationTreeAllocationBudgetBytes {
		t.Fatalf("tree build allocated %d bytes per build, budget %d", bytesPerBuild, navigationTreeAllocationBudgetBytes)
	}
	if allocs > navigationTreeAllocationBudgetAllocs {
		t.Fatalf("tree build made %.0f allocations per build, budget %d", allocs, navigationTreeAllocationBudgetAllocs)
	}
}

// countTreeSessions counts the top-level rows of every project tier.
func countTreeSessions(tree hubcore.Tree) int {
	total := 0
	for _, projects := range [][]hubcore.TreeProject{tree.Projects, tree.ArchivedProjects} {
		for _, project := range projects {
			total += len(project.Current) + len(project.Recent) + len(project.Archived)
		}
	}
	return total
}

func mustSessionID(tb testing.TB) string {
	tb.Helper()
	id, err := identifier.NewSessionID()
	if err != nil {
		tb.Fatal(err)
	}
	return id
}

// navigationScalingFixture is a hub with many restartRequired daemons and many
// past sessions, some in fork chains. It reproduces the shape that made one
// navigation build cost (past sessions x roster size).
func navigationScalingFixture(tb testing.TB, daemons, pastSessions int) *WebServer {
	tb.Helper()
	return navigationScalingFixtureWithWorkingDir(tb, daemons, pastSessions, func(i int) string {
		return fmt.Sprintf("/nonexistent/project-%d", i%60)
	})
}

// navigationScalingFixtureWithWorkingDir builds the scaling fixture with the
// session working directories chosen by workingDir.
func navigationScalingFixtureWithWorkingDir(tb testing.TB, daemons, pastSessions int, workingDir func(i int) string) *WebServer {
	tb.Helper()
	runDir := tb.TempDir()
	peer := protocolMismatchPeer(tb)
	for i := range daemons {
		id := mustSessionID(tb)
		writeRendezvous(tb, runDir, rendezvous.Entry{PID: 2000 + i, Protocol: "evener-appwire-v3", ThreadID: id, SessionID: id, WorkspaceRef: "local:" + id, Endpoint: peer})
	}
	roster := liveClaimRoster(runDir, &hubcore.StatusProber{})
	roster.Refresh()

	now := time.Now()
	metas := make([]schema.SessionMeta, 0, pastSessions)
	var previous string
	for i := range pastSessions {
		id := mustSessionID(tb)
		meta := schema.SessionMeta{ID: id, CreatedAt: now.Add(-time.Duration(i+1) * time.Minute), UpdatedAt: now.Add(-time.Duration(i) * time.Minute)}
		meta.EnvInfo.WorkingDir = workingDir(i)
		// Every third session forks the one before it, so ancestry walks have depth.
		if i%3 != 0 && previous != "" {
			meta.ParentSessionID = previous
		}
		previous = id
		metas = append(metas, meta)
	}
	past := hubcore.NewPastIndex("")
	past.SeedForTest(metas)
	// A hub always builds with its published remote cache (buildWeb wires the
	// runtime's), and the capture keys its shared metas projection on that
	// cache's generation, so the fixture carries one too.
	return NewWebServer(hubcore.WebConfig{
		HubAddr:           "127.0.0.1:9180",
		Past:              past,
		Roster:            roster,
		RemoteThreadCache: &hubcore.RemoteThreadCache{},
	})
}

func BenchmarkNavigationSnapshotInputs(b *testing.B) {
	web := navigationScalingFixture(b, 150, 5000)
	// One warm capture fills the shared metas projection, so the measurement
	// is the unchanged-generation cost a running hub pays per tick.
	web.navigationSnapshotInputs(b.Context())
	b.ResetTimer()
	for range b.N {
		web.navigationSnapshotInputs(b.Context())
	}
}

// BenchmarkNavigationSnapshotInputsExistingDirectories is the paired
// successful-directory variant of BenchmarkNavigationSnapshotInputs: the same
// fixture shape with real working directories instead of missing paths.
func BenchmarkNavigationSnapshotInputsExistingDirectories(b *testing.B) {
	root := b.TempDir()
	dirs := make([]string, 60)
	for i := range dirs {
		dirs[i] = filepath.Join(root, fmt.Sprintf("project-%d", i))
		if err := os.MkdirAll(dirs[i], 0o755); err != nil {
			b.Fatal(err)
		}
	}
	web := navigationScalingFixtureWithWorkingDir(b, 150, 5000, func(i int) string {
		return dirs[i%len(dirs)]
	})
	web.navigationSnapshotInputs(b.Context())
	b.ResetTimer()
	for range b.N {
		web.navigationSnapshotInputs(b.Context())
	}
}

func BenchmarkNavigationCapture(b *testing.B) {
	web := navigationScalingFixture(b, 150, 5000)
	source := webNavigationSource{web: web}
	// Warm the capture's shared metas projection: a running hub rebuilds the
	// tree every tick, but only reprojects the rows when their generations move.
	if _, err := source.Capture(b.Context(), "generation", time.Now()); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		if _, err := source.Capture(b.Context(), "generation", time.Now()); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkNavigationWakeUnchanged measures the replayed idle wake: the
// revision matches the last completed wake's, so the tick republishes the
// broker's last view and re-resolves project identity (rebuilding only on
// drift) instead of rebuilding the snapshot and re-deriving attention.
// BenchmarkNavigationWakeChanged is the same wake with the revision moved
// first, the poke shape: it rebuilds the snapshot and re-derives attention
// from it.
func BenchmarkNavigationWakeUnchanged(b *testing.B) {
	benchmarkNavigationWake(b, func(*hubcore.InputsVersion) {})
}

func BenchmarkNavigationWakeChanged(b *testing.B) {
	benchmarkNavigationWake(b, func(inputs *hubcore.InputsVersion) { inputs.Bump() })
}

func benchmarkNavigationWake(b *testing.B, beforeWake func(*hubcore.InputsVersion)) {
	web := navigationScalingFixture(b, 150, 5000)
	inputs := &hubcore.InputsVersion{}
	web.cfg.Inputs = inputs
	archive := closeOnCleanup(b, hubcore.NewArchiveStore(filepath.Join(b.TempDir(), "index.db")))
	watcher := hubcore.NewAttentionWatcher(func(appwire.AttentionChangedPayload) {})
	gate := &wakeRevisionGate{}
	runHubAttention(b.Context(), web, archive, watcher, gate)
	b.ResetTimer()
	for range b.N {
		beforeWake(inputs)
		runHubAttention(b.Context(), web, archive, watcher, gate)
	}
}

// A past session with incomplete ancestry that no incompatible or unconfirmed
// daemon can own must not withdraw rename from every other local session.
func TestNavigationOrphanSubagentDoesNotDisableRename(t *testing.T) {
	web := navigationScalingFixture(t, 2, 0)
	rootID, orphanID, missingParentID := mustSessionID(t), mustSessionID(t), mustSessionID(t)
	now := time.Now()
	web.cfg.Past.SeedForTest([]schema.SessionMeta{
		{ID: rootID, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute)},
		{ID: orphanID, ParentSessionID: missingParentID, IsSubagent: true, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Minute)},
	})
	snapshot, err := webNavigationSource{web: web}.Capture(t.Context(), "generation", now)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.Inputs.Renameable[rootID] && !snapshot.Inputs.Renameable[localAppRef(rootID)] {
		t.Errorf("unrelated orphaned subagent disabled rename for %s: %v", rootID, snapshot.Inputs.Renameable)
	}
}

// Ownership verification follows the descendants of restartRequired daemons,
// not every past session.
func TestNavigationOwnershipWalksOnlyAffectedSessions(t *testing.T) {
	web := navigationScalingFixture(t, 3, 300)
	daemon := web.cfg.Roster.List()[0]
	child, grandchild := mustSessionID(t), mustSessionID(t)
	now := time.Now()
	rows := web.cfg.Past.Rows()
	metas := make([]schema.SessionMeta, 0, len(rows)+2)
	for _, row := range rows {
		metas = append(metas, row.Meta())
	}
	metas = append(metas,
		schema.SessionMeta{ID: child, ParentSessionID: daemon.SessionID, JobTreeRootSessionID: daemon.SessionID, CreatedAt: now.Add(-time.Hour), UpdatedAt: now},
		schema.SessionMeta{ID: grandchild, ParentSessionID: child, JobTreeRootSessionID: daemon.SessionID, CreatedAt: now.Add(-time.Hour), UpdatedAt: now},
	)
	web.cfg.Past.SeedForTest(metas)
	walks := 0
	old := hubRosterList
	hubRosterList = func(r *hubcore.Roster) []hubcore.LiveEntry {
		walks++
		return old(r)
	}
	t.Cleanup(func() { hubRosterList = old })

	snapshot := web.navigationSnapshotInputs(t.Context())
	// The fixture writes no delegate descriptors, so verifying the affected
	// descendants must fail and surface, exactly as a missing descriptor does.
	if snapshot.ownershipErr == nil {
		t.Error("unverifiable descendants of a restartRequired daemon reported no ownership error")
	}
	if walks > 4 {
		t.Errorf("ownership walked %d sessions for 2 affected descendants among 302 past sessions", walks)
	}
}

// buildRecords returns the captured navigation-build records, in order.
func buildRecords(logs *logCapture) []capturedLog {
	var out []capturedLog
	for _, rec := range logs.all() {
		if _, ok := rec.attrs["event"]; ok {
			out = append(out, rec)
		}
	}
	return out
}

func navigationStatsFixture(t *testing.T, logs *logCapture) *WebServer {
	t.Helper()
	now := time.Now()
	meta := func(dir string, age time.Duration, subagentOf string) schema.SessionMeta {
		m := schema.SessionMeta{ID: mustSessionID(t), CreatedAt: now.Add(-age - time.Hour), UpdatedAt: now.Add(-age)}
		m.EnvInfo.WorkingDir = dir
		if subagentOf != "" {
			m.IsSubagent = true
			m.ParentSessionID = subagentOf
		}
		return m
	}
	active := meta("/nonexistent/active", time.Hour, "")
	metas := []schema.SessionMeta{
		active,
		meta("/nonexistent/active", time.Hour, active.ID),
		meta("/nonexistent/active", 30*24*time.Hour, ""),
		meta("/nonexistent/active", 31*24*time.Hour, ""),
	}
	old := meta("/nonexistent/old", 60*24*time.Hour, "")
	metas = append(metas, old, meta("/nonexistent/old", 61*24*time.Hour, ""), meta("/nonexistent/old", 62*24*time.Hour, ""),
		meta("/nonexistent/old", 60*24*time.Hour, old.ID))
	past := hubcore.NewPastIndex("")
	past.SeedForTest(metas)
	return NewWebServer(hubcore.WebConfig{HubAddr: "127.0.0.1:9180", Past: past, Log: logs.logger()})
}

// A completed build reports its size: roots versus subagents, and archived
// roots split by whether their project is wholly archived.
func TestNavigationBuildLogsCountsForFixture(t *testing.T) {
	logs := &logCapture{}
	web := navigationStatsFixture(t, logs)
	service := newNavigationService(navigationServiceConfig{
		Source:    webNavigationSource{web: web},
		Log:       logs.logger(),
		statsSlow: time.Nanosecond,
	})
	if _, err := service.Refresh(t.Context(), navigationChangeHint{}); err != nil {
		t.Fatal(err)
	}
	records := buildRecords(logs)
	if len(records) != 1 {
		t.Fatalf("build records = %+v, want exactly one", records)
	}
	attrs := records[0].attrs
	if got := attrs["event"]; got != "completed" {
		t.Errorf("event = %v, want completed", got)
	}
	want := map[string]int64{
		"metas":                            8,
		"subagents":                        2,
		"roots":                            6,
		"archived_roots":                   5,
		"archived_roots_archived_projects": 3,
		"archived_roots_active_projects":   2,
		"dirs":                             2,
		"live":                             0,
		"restarts":                         0,
	}
	for key, value := range want {
		if got, ok := attrs[key].(int64); !ok || got != value {
			t.Errorf("%s = %v, want %d (record %+v)", key, attrs[key], value, records[0])
		}
	}
	for _, key := range []string{"total", "inputs", "resolve", "tree", "projection", "fingerprints", "next_states", "resources"} {
		if _, ok := attrs[key]; !ok {
			t.Errorf("record lacks %s: %+v", key, records[0])
		}
	}
	if n, ok := attrs["resources"].(int64); !ok || n == 0 {
		t.Errorf("resources = %v, want a positive count", attrs["resources"])
	}
}

// Fast builds stay quiet, including the first: a chatty hub must not log every
// invalidation, and a test that builds a hub must print nothing.
func TestNavigationFastBuildsDoNotLog(t *testing.T) {
	logs := &logCapture{}
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.Log = logs.logger()
		cfg.statsSlow = time.Hour
	})
	for _, title := range []string{"one", "two", "three"} {
		source.changeTitle(title)
		if _, err := service.Refresh(t.Context(), navigationChangeHint{}); err != nil {
			t.Fatal(err)
		}
	}
	if records := buildRecords(logs); len(records) != 0 {
		t.Errorf("build records = %+v, want none", records)
	}
}

// A fast build logs once the periodic interval has passed since the service
// started or last logged.
func TestNavigationFastBuildLogsPeriodically(t *testing.T) {
	logs := &logCapture{}
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	now := time.Unix(1_700_000_000, 0).UTC()
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.Log = logs.logger()
		cfg.statsSlow = time.Hour
		cfg.Now = func() time.Time { return now }
	})
	source.changeTitle("before the interval")
	if _, err := service.Refresh(t.Context(), navigationChangeHint{}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(navigationBuildStatsInterval)
	source.changeTitle("after the interval")
	if _, err := service.Refresh(t.Context(), navigationChangeHint{}); err != nil {
		t.Fatal(err)
	}
	source.changeTitle("right after the periodic line")
	if _, err := service.Refresh(t.Context(), navigationChangeHint{}); err != nil {
		t.Fatal(err)
	}
	if records := buildRecords(logs); len(records) != 1 {
		t.Errorf("build records = %+v, want exactly the periodic line", records)
	}
}

// A build whose source moves mid-capture is retried; the line says how often.
func TestNavigationBuildLogCountsRestarts(t *testing.T) {
	logs := &logCapture{}
	inner := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	source := &restartingNavigationSource{testNavigationSource: inner}
	service := newNavigationService(navigationServiceConfig{
		Source:     source,
		Generation: func() (string, error) { return "00112233445566778899aabbccddeeff", nil },
		Now:        func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
		Log:        logs.logger(),
		statsSlow:  time.Nanosecond,
	})
	if _, err := service.Refresh(t.Context(), navigationChangeHint{}); err != nil {
		t.Fatal(err)
	}
	records := buildRecords(logs)
	if len(records) != 1 {
		t.Fatalf("build records = %+v, want one", records)
	}
	if got := records[0].attrs["restarts"]; got != int64(1) {
		t.Errorf("restarts = %v, want 1 (record %+v)", got, records[0])
	}
}

type restartingNavigationSource struct {
	*testNavigationSource
	once sync.Once
}

func (s *restartingNavigationSource) Capture(ctx context.Context, generation string, now time.Time) (navigationSourceSnapshot, error) {
	snapshot, err := s.testNavigationSource.Capture(ctx, generation, now)
	s.once.Do(func() { s.changeTitle("moved mid-capture") })
	return snapshot, err
}

// A build that hits its deadline always logs, and names the phase it was in.
func TestNavigationBuildTimeoutAlwaysLogs(t *testing.T) {
	logs := &logCapture{}
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	source.entered, source.release = make(chan struct{}), make(chan struct{})
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.Log = logs.logger()
		cfg.BuildTimeout = 20 * time.Millisecond
	})
	if _, err := service.Refresh(t.Context(), navigationChangeHint{}); err == nil {
		t.Fatal("refresh of a blocked capture succeeded")
	}
	records := buildRecords(logs)
	if len(records) != 1 || records[0].attrs["event"] != "timeout" || records[0].attrs["phase"] != "capture" {
		t.Fatalf("build records = %+v, want one timeout record naming the capture phase", records)
	}
	if got := records[0].attrs["restarts"]; got != int64(0) {
		t.Errorf("restarts = %v, want 0", got)
	}
}

// The timeout line names the phase that was running, not the next one.
func TestNavigationBuildTimeoutNamesProjectionPhase(t *testing.T) {
	old := buildNavigationServiceProjectionContext
	buildNavigationServiceProjectionContext = func(ctx context.Context, _ navigationBuildInputs) (navigationProjection, error) {
		<-ctx.Done()
		return navigationProjection{}, ctx.Err()
	}
	t.Cleanup(func() { buildNavigationServiceProjectionContext = old })
	logs := &logCapture{}
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.Log = logs.logger()
		cfg.BuildTimeout = 20 * time.Millisecond
	})
	if _, err := service.Refresh(t.Context(), navigationChangeHint{}); err == nil {
		t.Fatal("refresh with a stuck projection succeeded")
	}
	records := buildRecords(logs)
	if len(records) != 1 || records[0].attrs["event"] != "timeout" || records[0].attrs["phase"] != "projection" {
		t.Fatalf("build records = %+v, want one timeout record naming projection", records)
	}
}

// A build that fails before its deadline logs the phase and the error, so a
// navigation surface that stops updating has a cause in the hub log.
func TestNavigationBuildFailureLogsPhaseAndError(t *testing.T) {
	captureErr := errors.New("favorite store unreadable")
	projectionErr := errors.New("projection refused")
	for _, tc := range []struct {
		name  string
		phase string
		want  error
		setup func(t *testing.T, source *testNavigationSource)
	}{
		{
			name:  "capture",
			phase: "capture",
			want:  captureErr,
			setup: func(_ *testing.T, source *testNavigationSource) { source.err = captureErr },
		},
		{
			name:  "projection",
			phase: "projection",
			want:  projectionErr,
			setup: func(t *testing.T, _ *testNavigationSource) {
				old := buildNavigationServiceProjectionContext
				buildNavigationServiceProjectionContext = func(context.Context, navigationBuildInputs) (navigationProjection, error) {
					return navigationProjection{}, projectionErr
				}
				t.Cleanup(func() { buildNavigationServiceProjectionContext = old })
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := &logCapture{}
			source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
			tc.setup(t, source)
			service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
				cfg.Log = logs.logger()
				cfg.statsSlow = time.Hour
			})
			if _, err := service.Refresh(t.Context(), navigationChangeHint{}); !errors.Is(err, tc.want) {
				t.Fatalf("refresh error = %v, want %v", err, tc.want)
			}
			records := logs.all()
			if len(records) != 1 {
				t.Fatalf("log records = %+v, want one failure record carrying phase, stats and error", records)
			}
			if got := records[0].attrs["event"]; got != "failed" {
				t.Errorf("logged event = %v, want failed", got)
			}
			if got := records[0].attrs["phase"]; got != tc.phase {
				t.Errorf("logged phase = %v, want %q", got, tc.phase)
			}
			if loggedErr, ok := records[0].attrs["error"].(error); !ok || !errors.Is(loggedErr, tc.want) {
				t.Errorf("logged error = %v, want %v", records[0].attrs["error"], tc.want)
			}
		})
	}
}

// A build canceled because the service is stopping is not a failure worth a
// line: shutdown would otherwise log one per in-flight build.
func TestNavigationBuildCanceledByStopDoesNotLog(t *testing.T) {
	logs := &logCapture{}
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	source.entered, source.release = make(chan struct{}), make(chan struct{})
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.Log = logs.logger()
	})
	refreshed := make(chan error, 1)
	go func() {
		_, err := service.Refresh(t.Context(), navigationChangeHint{})
		refreshed <- err
	}()
	<-source.entered
	service.stopLifecycle()
	if err := <-refreshed; err == nil {
		t.Fatal("refresh of a build canceled by stop succeeded")
	}
	if records := logs.all(); len(records) != 0 {
		t.Errorf("log records = %+v, want none", records)
	}
}

// A finalized flight's tail can log while the next flight's build finishes, so
// the log's last-logged time must tolerate concurrent callers (run with -race).
func TestNavigationBuildStatsLogToleratesConcurrentBuilds(t *testing.T) {
	logs := &logCapture{}
	statsLog := navigationBuildStatsLog{log: logs.logger(), lastLogged: time.Unix(1_700_000_000, 0)}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			statsLog.completed(navigationBuildStats{}, time.Unix(1_700_000_000, 0).Add(navigationBuildStatsInterval))
			statsLog.timedOut(navigationBuildStats{phase: "capture"})
		})
	}
	wg.Wait()
	if records := buildRecords(logs); len(records) != 9 {
		t.Errorf("build records = %d, want 1 completed plus 8 timeouts", len(records))
	}
}

// Regression: persistent capture failure + one armed invalidation must be
// PACED (bounded attempts) and must not grow the pending hint.
func TestNavigationStartPacesPersistentForcedRefreshFailures(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	source := newTestNavigationSource(now)
	source.nextBoundary = now.Add(24 * time.Hour)
	retitling := &perCaptureRetitleSource{inner: source}
	var attempts atomic.Int64
	wrapped := &countingSource{inner: retitling, captures: &attempts}
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.Source = wrapped
		cfg.RetryAfter = 50 * time.Millisecond
		start := time.Now()
		base := time.Unix(1_700_000_000, 0).UTC()
		cfg.Now = func() time.Time { return base.Add(time.Since(start)) }
		cfg.NewTimer = func(delay time.Duration) navigationTimer {
			timer := &fakeNavigationTimer{delay: delay, ch: make(chan time.Time, 1)}
			go func() {
				time.Sleep(delay)
				select {
				case timer.ch <- time.Now():
				default:
				}
			}()
			return timer
		}
	})
	source.mu.Lock()
	source.captured = make(chan struct{}, 256)
	source.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go service.Start(ctx)
	time.Sleep(50 * time.Millisecond)
	source.mu.Lock()
	source.err = errBoom
	source.mu.Unlock()
	service.Invalidate(navigationChangeHint{Projects: []string{"p1"}})
	// Let it fail persistently for 500ms.
	time.Sleep(500 * time.Millisecond)
	service.mu.Lock()
	hintLen := len(service.pendingHint.Projects)
	service.mu.Unlock()
	n := attempts.Load()
	cancel()
	if n > 40 {
		t.Fatalf("capture attempts = %d in 500ms with retryAfter=50ms — unpaced spin", n)
	}
	if hintLen != 1 {
		t.Fatalf("pending hint Projects length = %d, want 1 (no doubling)", hintLen)
	}
}

type countingSource struct {
	inner    navigationSource
	captures *atomic.Int64
}

func (c *countingSource) Revision() navigationSourceRevision { return c.inner.Revision() }
func (c *countingSource) Capture(ctx context.Context, generation string, now time.Time) (navigationSourceSnapshot, error) {
	c.captures.Add(1)
	return c.inner.Capture(ctx, generation, now)
}

var errBoom = &staticError{}

type staticError struct{}

func (*staticError) Error() string { return "persistent failure" }

// waitCapture consumes one capture signal, failing the test if none arrives.
func waitCapture(t *testing.T, captured <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-captured:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for capture: %s", label)
	}
}

// waitTimer consumes one park timer, failing the test if none arrives.
func waitTimer(t *testing.T, created <-chan *fakeNavigationTimer, label string) *fakeNavigationTimer {
	t.Helper()
	select {
	case timer := <-created:
		return timer
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for park: %s", label)
		return nil
	}
}

// The boundary branch must shorten its park to the retry deadline: with a 24h
// boundary and retryAfter far shorter, a park that has a retry pending is the
// retry window, not the boundary.
//
// The failure is scripted by capture index - the second capture (the forced
// refresh for the invalidation) fails while the first (initial build) and third
// (the loop's own follow-up rebuild) succeed - so the sequence the loop walks
// is fixed. The earlier shape failed the first forced capture by clearing a
// shared err field after reading one buffered capture signal, which raced the
// forced refresh: when the refresh ran before the clear the loop correctly
// parked on the retry deadline and the test's boundary expectation failed, and
// when it ran after, the refresh succeeded and the test never exercised the
// shortening at all.
func TestNavigationBoundaryParkShortensToRetryDeadline(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	source := newTestNavigationSource(now)
	source.nextBoundary = now.Add(24 * time.Hour)
	source.captured = make(chan struct{}, 16)
	scripted := &scriptedFailureSource{inner: source, fail: func(call int64) bool { return call == 2 }}
	created := make(chan *fakeNavigationTimer, 16)
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.Source = scripted
		cfg.RetryAfter = 10 * time.Millisecond
		start := time.Now()
		base := time.Unix(1_700_000_000, 0).UTC()
		cfg.Now = func() time.Time { return base.Add(time.Since(start)) }
		cfg.NewTimer = func(delay time.Duration) navigationTimer {
			timer := &fakeNavigationTimer{delay: delay, ch: make(chan time.Time, 1)}
			created <- timer
			go func() {
				time.Sleep(delay)
				select {
				case timer.ch <- time.Now():
				default:
				}
			}()
			return timer
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go service.Start(ctx)

	// The initial build succeeds and the loop parks on the full 24h boundary.
	waitCapture(t, source.captured, "initial build")
	boundaryPark := waitTimer(t, created, "boundary park")
	if d := boundaryPark.delay; d < 24*time.Hour-time.Second {
		t.Fatalf("initial park = %v, want the 24h boundary", d)
	}

	// The invalidation's forced refresh fails, arming the retry deadline; the
	// loop's follow-up rebuild then succeeds and parks again. That park must be
	// the retry window - far below the boundary - because the retry is pending.
	service.Invalidate(navigationChangeHint{Projects: []string{"p1"}})
	waitCapture(t, source.captured, "failed forced refresh")
	waitCapture(t, source.captured, "follow-up rebuild")
	retryPark := waitTimer(t, created, "retry-deadline park")
	if retryPark.delay > time.Second {
		t.Fatalf("post-failure park = %v, want the retry window (~retryAfter 10ms), not the 24h boundary", retryPark.delay)
	}
}

// scriptedFailureSource fails exactly the capture calls its script names,
// making multi-step retry interleavings deterministic without racing on a
// shared err field.
type scriptedFailureSource struct {
	inner navigationSource
	calls atomic.Int64
	fail  func(call int64) bool
}

func (s *scriptedFailureSource) Revision() navigationSourceRevision { return s.inner.Revision() }

func (s *scriptedFailureSource) Capture(ctx context.Context, generation string, now time.Time) (navigationSourceSnapshot, error) {
	call := s.calls.Add(1)
	snapshot, err := s.inner.Capture(ctx, generation, now)
	if err == nil && s.fail(call) {
		return navigationSourceSnapshot{}, errBoom
	}
	return snapshot, err
}

// A retry-deadline wake is NOT a time-boundary crossing. When the boundary
// park ends early because a failed forced refresh's retry came due, the loop
// must retry the pending invalidation as-is — not stamp a spurious
// navigationChangeHint{Time: true} (and bump the pending epoch) as if the
// snapshot's time boundary had elapsed.
func TestNavigationRetryDeadlineWakeDoesNotStampTimeHint(t *testing.T) {
	base := time.Unix(1_700_000_000, 0).UTC()
	source := newTestNavigationSource(base)
	source.nextBoundary = base.Add(24 * time.Hour)
	source.captured = make(chan struct{}, 16)
	// Capture 1 (initial build) succeeds; capture 2 (the forced refresh for
	// the invalidation) fails and arms the retry deadline; capture 3 (the
	// scheduler's own rebuild) succeeds so the loop reaches the boundary
	// park; every later capture (the paced retries) fails.
	scripted := &scriptedFailureSource{inner: source, fail: func(call int64) bool {
		return call == 2 || call >= 4
	}}
	created := make(chan *fakeNavigationTimer, 16)
	var clockMu sync.Mutex
	now := base
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.Source = scripted
		cfg.RetryAfter = time.Minute
		cfg.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		cfg.NewTimer = func(delay time.Duration) navigationTimer {
			timer := &fakeNavigationTimer{delay: delay, ch: make(chan time.Time, 1)}
			created <- timer
			return timer
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go service.Start(ctx)
	waitCapture(t, source.captured, "initial build")
	waitTimer(t, created, "boundary park")
	service.Invalidate(navigationChangeHint{Projects: []string{"p1"}})
	waitCapture(t, source.captured, "failed forced refresh")
	waitCapture(t, source.captured, "scheduler rebuild")
	retryPark := waitTimer(t, created, "retry-deadline park")
	if retryPark.delay != time.Minute {
		t.Fatalf("retry park delay = %v, want retryAfter (1m)", retryPark.delay)
	}
	// The retry deadline comes due — a minute passed, nowhere near the 24h
	// snapshot boundary — and the park's timer fires.
	clockMu.Lock()
	now = base.Add(time.Minute + time.Second)
	clockMu.Unlock()
	retryPark.ch <- now
	waitCapture(t, source.captured, "paced retry")
	service.mu.Lock()
	hint := service.pendingHint
	service.mu.Unlock()
	if hint.Time {
		t.Fatal("retry-deadline wake stamped navigationChangeHint{Time: true}: a failed retry is not a time-boundary crossing")
	}
	if len(hint.Projects) != 1 || hint.Projects[0] != "p1" {
		t.Fatalf("pending hint Projects = %v, want the armed invalidation preserved as [p1]", hint.Projects)
	}
}

// Regression: with no session-age boundary, the scheduler's zero-boundary
// park must still consume a pending source invalidation. A Sources hint whose
// rebuild has no fingerprint delta publishes nothing from an ordinary capture,
// so without the forced refresh the manifest never reaches a stale client.
func TestNavigationStartPublishesSourceHintWithoutBoundary(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	source := newTestNavigationSource(now)
	source.mu.Lock()
	source.captured = make(chan struct{}, 4)
	source.mu.Unlock()
	service := newTestNavigationService(t, source, func(cfg *navigationServiceConfig) {
		cfg.RetryAfter = 20 * time.Millisecond
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		service.Start(ctx)
		close(done)
	}()
	defer func() {
		cancel()
		waitNavigationSignal(t, done, "scheduler shutdown")
	}()
	waitCapture(t, source.captured, "initial build")
	deadline := time.Now().Add(5 * time.Second)
	for service.Stats().CoreBuilds == 0 {
		if time.Now().After(deadline) {
			t.Fatal("initial build did not commit")
		}
		time.Sleep(time.Millisecond)
	}

	service.Invalidate(navigationChangeHint{Sources: true})

	timeout := time.After(5 * time.Second)
	for {
		select {
		case <-service.PublicationReady():
			publications := service.DrainPublications()
			if len(publications) != 1 || !hasNavigationTarget(publications[0].Targets, appwire.NavigationTargetManifest, "") {
				t.Fatalf("publications = %+v, want one manifest target", publications)
			}
			return
		case <-timeout:
			t.Fatal("scheduler did not publish the sources invalidation")
		}
	}
}

type navigationPublisherRecorder struct {
	mu      sync.Mutex
	methods []string
	items   []appwire.NavigationInvalidatedPayload
	seen    chan struct{}
	entered chan struct{}
	release chan struct{}
}

func waitNavigationSignal(t *testing.T, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func (p *navigationPublisherRecorder) BroadcastAll(method string, params any) {
	payload := params.(appwire.NavigationInvalidatedPayload)
	p.mu.Lock()
	p.methods = append(p.methods, method)
	p.items = append(p.items, payload)
	p.mu.Unlock()
	p.seen <- struct{}{}
	if p.entered != nil {
		select {
		case p.entered <- struct{}{}:
		default:
		}
		<-p.release
	}
}

func (p *navigationPublisherRecorder) snapshot() ([]string, []appwire.NavigationInvalidatedPayload) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.methods...), append([]appwire.NavigationInvalidatedPayload(nil), p.items...)
}

func TestNavigationPublisherLifecycleCoalescesReadinessAndBroadcastsFIFOOnce(t *testing.T) {
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	service := newTestNavigationService(t, source)
	if _, err := service.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
		t.Fatal(err)
	}
	recorder := &navigationPublisherRecorder{
		seen:    make(chan struct{}, 4),
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	source.changeTitle("first")
	first, err := service.Refresh(t.Context(), navigationChangeHint{Projects: []string{"p1"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		runNavigationPublisher(ctx, service, recorder)
		close(done)
	}()
	waitNavigationSignal(t, recorder.entered, "first BroadcastAll") // blocked
	source.changeTitle("two")
	second, err := service.Refresh(t.Context(), navigationChangeHint{AllLoadedProjects: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := source.captureCount(); got != 3 {
		t.Fatalf("captures while publisher blocked = %d, want initial plus two refreshes", got)
	}
	close(recorder.release)
	for range 2 {
		waitNavigationSignal(t, recorder.seen, "broadcast")
	}

	methods, payloads := recorder.snapshot()
	if len(methods) != 2 || len(payloads) != 2 {
		t.Fatalf("broadcasts = %d/%d, want two", len(methods), len(payloads))
	}
	for _, method := range methods {
		if method != appwire.NotifyEvenerNavigationInvalidated {
			t.Fatalf("method = %q", method)
		}
	}
	if payloads[0].Sequence != 1 || payloads[1].Sequence != 2 {
		t.Fatalf("broadcast order = %d,%d; refresh outcomes = %+v,%+v", payloads[0].Sequence, payloads[1].Sequence, first, second)
	}
	if got := service.DrainPublications(); len(got) != 0 {
		t.Fatalf("publisher left publications queued: %+v", got)
	}
	select {
	case <-service.PublicationReady():
		t.Fatal("publisher left duplicate readiness token")
	default:
	}
	cancel()
	waitNavigationSignal(t, done, "publisher shutdown")
}

func TestNavigationPublisherDrainDoesNotRefresh(t *testing.T) {
	source := newTestNavigationSource(time.Unix(1_700_000_000, 0).UTC())
	service := newTestNavigationService(t, source)
	if _, err := service.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
		t.Fatal(err)
	}
	before := source.captureCount()
	if got := service.DrainPublications(); len(got) != 0 {
		t.Fatalf("empty drain = %+v", got)
	}
	if got := source.captureCount(); got != before {
		t.Fatalf("drain started capture: before=%d after=%d", before, got)
	}
}

// blockingNavigationSource blocks its capture until the build context ends,
// then serves stable snapshots. It reproduces a forced receipt refresh that
// times out and a later recovery capture that can commit the same change.
type blockingNavigationSource struct {
	*testNavigationSource
	block atomic.Bool
}

func (s *blockingNavigationSource) Capture(ctx context.Context, generation string, now time.Time) (navigationSourceSnapshot, error) {
	if s.block.Load() {
		<-ctx.Done()
		return navigationSourceSnapshot{}, ctx.Err()
	}
	return s.testNavigationSource.Capture(ctx, generation, now)
}

// A forced refresh tells a mutation handler whether a deadline is deferrable
// (a rebuild is armed to publish the receipt) or permanent (no later receipt
// can arrive). The deferred claim is true only when a rebuild is actually
// pending, and permanent failures stay errors.
func TestNavigationRefreshDistinguishesDeferredDeadlineFromPermanentFailure(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()

	t.Run("deadline with an armed rebuild defers", func(t *testing.T) {
		service := newChurningNavigationService(t)
		service.Invalidate(navigationChangeHint{AllLoadedProjects: true})

		mutation, err := service.Refresh(t.Context(), navigationChangeHint{AllLoadedProjects: true})
		if err != nil {
			t.Fatalf("refresh with an armed rebuild failed: %v", err)
		}
		assertDeferredNavigationReceipt(t, service, mutation)
		if _, pending := service.pendingAttemptAt(); !pending {
			t.Fatal("deferred receipt consumed the invalidation whose rebuild it claims is pending")
		}
	})

	t.Run("deadline without an armed rebuild stays an error", func(t *testing.T) {
		service := newChurningNavigationService(t)

		mutation, err := service.Refresh(t.Context(), navigationChangeHint{AllLoadedProjects: true})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want the deadline", err)
		}
		var status interface{ StatusCode() int }
		if !errors.As(err, &status) || status.StatusCode() != 503 {
			t.Fatalf("error = %T %v, want a typed 503", err, err)
		}
		if mutation.Deferred {
			t.Fatalf("mutation = %+v, want no deferred claim without a pending rebuild", mutation)
		}
	})

	t.Run("permanent failures stay errors", func(t *testing.T) {
		generation := newTestNavigationService(t, newTestNavigationSource(now), func(cfg *navigationServiceConfig) {
			cfg.Generation = func() (string, error) { return "", errors.New("entropy unavailable") }
		})
		noSource := newNavigationService(navigationServiceConfig{
			Generation: func() (string, error) { return "00112233445566778899aabbccddeeff", nil },
		})
		sequence := newTestNavigationService(t, newTestNavigationSource(now))
		sequence.mu.Lock()
		sequence.sequence = maxNavigationSafeInteger
		sequence.mu.Unlock()

		for _, test := range []struct {
			name    string
			service *NavigationService
		}{
			{name: "generation failure", service: generation},
			{name: "missing source", service: noSource},
			{name: "sequence exhausted", service: sequence},
		} {
			t.Run(test.name, func(t *testing.T) {
				mutation, err := test.service.Refresh(t.Context(), navigationChangeHint{})
				if err == nil {
					t.Fatalf("refresh succeeded, want a permanent failure")
				}
				if mutation.Deferred {
					t.Fatalf("mutation = %+v, want no deferred claim for a permanent failure", mutation)
				}
			})
		}
	})
}

// A forced receipt refresh can time out while its source change is still
// uncommitted. The scheduler's next successful capture must publish that
// change, not advance the fingerprints silently and let the later forced
// refresh clear the invalidation without a publication.
func TestNavigationRecoveryCapturePublishesAPendingInvalidationAfterATimedOutRefresh(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	source := &blockingNavigationSource{testNavigationSource: newTestNavigationSource(now)}
	service := newTestNavigationService(t, source.testNavigationSource, func(cfg *navigationServiceConfig) {
		cfg.Source = source
		cfg.BuildTimeout = 20 * time.Millisecond
	})
	if _, err := service.readV3(t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
		t.Fatal(err)
	}

	// The store change arms the rebuild before the handler's forced refresh.
	service.Invalidate(navigationChangeHint{AllLoadedProjects: true})
	source.changeTitle("favorited")
	source.block.Store(true)
	mutation, err := service.Refresh(t.Context(), navigationChangeHint{AllLoadedProjects: true})
	if err != nil {
		t.Fatalf("forced refresh: %v", err)
	}
	if !mutation.Deferred {
		t.Fatalf("mutation = %+v, want a deferred receipt", mutation)
	}

	// The source stabilizes. Start's non-forced recovery capture is the first
	// build that can commit the change; it must publish the invalidation.
	source.block.Store(false)
	flight, err := service.ensureSnapshot(t.Context(), false, nil)
	if err != nil {
		t.Fatalf("recovery capture: %v", err)
	}
	if flight.err != nil {
		t.Fatalf("recovery capture error: %v", flight.err)
	}
	publications := service.DrainPublications()
	if len(publications) != 1 {
		t.Fatalf("publications = %+v, want one recovery publication", publications)
	}
	if !hasNavigationTarget(publications[0].Targets, appwire.NavigationTargetProject, "p1") {
		t.Fatalf("recovery targets = %+v, want project p1", publications[0].Targets)
	}
	if targets := publications[0].Targets; len(targets) == 0 || targets[len(targets)-1].Kind != appwire.NavigationTargetAllLoadedProjects {
		t.Fatalf("recovery targets = %+v, want the all-loaded-projects wildcard", publications[0].Targets)
	}
	if got := service.Capability().Sequence; got != 1 {
		t.Fatalf("sequence = %d, want one recovery publication", got)
	}
	if _, pending := service.pendingAttemptAt(); pending {
		t.Fatal("recovery capture left the invalidation it published armed for a second publication")
	}
}

// rootSignalHub is a hub over a disk-backed past index holding one root and one
// subagent of it, wired to navigation the way runMain wires it.
type rootSignalHub struct {
	t        *testing.T
	web      *WebServer
	past     *hubcore.PastIndex
	inputs   *hubcore.InputsVersion
	project  identifier.Project
	stateDir string
	rootID   string
	subID    string
	base     time.Time
}

func newRootSignalHub(t *testing.T) *rootSignalHub {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(work)
	if err != nil {
		t.Fatal(err)
	}
	h := &rootSignalHub{
		t:        t,
		project:  project,
		stateDir: filepath.Join(root, "projects", project.ID),
		rootID:   projectDeleteCanonicalSessionIDs[0],
		subID:    projectDeleteCanonicalSessionIDs[1],
		base:     time.Unix(1_700_000_000, 0).UTC(),
		inputs:   &hubcore.InputsVersion{},
	}
	h.save(h.rootID, "root", h.base, "")
	h.save(h.subID, "sub", h.base, h.rootID)
	h.past = closeOnCleanup(t, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	if _, err := h.past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	h.web = NewWebServer(hubcore.WebConfig{Past: h.past, Roster: hubcore.NewRosterWithEntries(), Inputs: h.inputs})
	wirePastNavigation(h.past, h.inputs.Bump, h.web.navigation)
	h.read() // prime the retained snapshot
	return h
}

// save writes a session meta; a non-empty parent makes it a subagent of it.
func (h *rootSignalHub) save(id, name string, updatedAt time.Time, parent string) {
	h.t.Helper()
	meta := schema.SessionMeta{ID: id, Name: name, UpdatedAt: updatedAt, EnvInfo: schema.EnvironmentInfo{WorkingDir: h.project.CanonicalPath}}
	if parent != "" {
		meta.ParentSessionID, meta.JobTreeRootSessionID, meta.IsSubagent = parent, parent, true
	}
	if err := schema.SaveSessionMeta(h.stateDir, meta); err != nil {
		h.t.Fatal(err)
	}
}

// read serves the manifest, which rebuilds navigation when it is stale.
func (h *rootSignalHub) read() {
	h.t.Helper()
	if _, err := h.web.navigation.readV3(h.t.Context(), navigationResourceKey{Kind: navigationResourceManifest}, nil); err != nil {
		h.t.Fatal(err)
	}
}

func (h *rootSignalHub) builds() uint64 { return h.web.navigation.Stats().CoreBuilds }

func (h *rootSignalHub) locationStatus(id string) string {
	h.t.Helper()
	response, err := h.web.navigation.readV3(h.t.Context(), navigationResourceKey{Kind: navigationResourceLocation, ID: "local:" + id}, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	return response.Response.Status
}

func TestNavigationRootSignal_SubagentAutosaveDoesNotRebuild(t *testing.T) {
	h := newRootSignalHub(t)
	builds, inputs := h.builds(), h.inputs.Load()

	h.save(h.subID, "sub", h.base.Add(time.Minute), h.rootID) // an autosave
	h.past.RefreshOne(h.subID)
	h.save(h.subID, "sub retitled", h.base.Add(2*time.Minute), h.rootID)
	h.past.RefreshOne(h.subID)
	h.read()

	if got := h.builds(); got != builds {
		t.Fatalf("navigation core builds = %d after subagent writes, want %d", got, builds)
	}
	if got := h.inputs.Load(); got != inputs {
		t.Fatalf("inputs version moved from %d to %d on subagent-only writes", inputs, got)
	}
}

// An unchanged rebuild reuses the decoded rows, so it produces the same root
// fingerprint and must leave navigation's retained snapshot alone. This is the
// payoff the identity cache exists to protect: the sweep can run every tick
// without invalidating readers when nothing on disk moved.
func TestNavigationRootSignal_UnchangedRebuildDoesNotRebuild(t *testing.T) {
	h := newRootSignalHub(t)
	builds, inputs := h.builds(), h.inputs.Load()

	if fired, err := h.past.Rebuild(); err != nil {
		t.Fatal(err)
	} else if fired {
		t.Fatal("an unchanged rebuild reported a root change")
	}
	h.read()

	if got := h.builds(); got != builds {
		t.Fatalf("navigation core builds = %d after an unchanged rebuild, want %d", got, builds)
	}
	if got := h.inputs.Load(); got != inputs {
		t.Fatalf("inputs version moved from %d to %d on an unchanged rebuild", inputs, got)
	}
}

func TestNavigationRootSignal_RootRenameRebuilds(t *testing.T) {
	h := newRootSignalHub(t)
	builds, inputs := h.builds(), h.inputs.Load()

	h.save(h.rootID, "renamed", h.base.Add(time.Minute), "")
	h.past.RefreshOne(h.rootID)
	h.read()

	if got := h.builds(); got != builds+1 {
		t.Fatalf("navigation core builds = %d after a root rename, want %d", got, builds+1)
	}
	if h.inputs.Load() == inputs {
		t.Fatal("inputs version did not move on a root rename")
	}
}

func TestNavigationRootSignal_SubagentAddedOrRemovedRebuilds(t *testing.T) {
	h := newRootSignalHub(t)
	otherID := mustSessionID(t)
	builds := h.builds()

	h.save(otherID, "other", h.base, h.rootID)
	if _, err := h.past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	h.read()
	if got := h.builds(); got != builds+1 {
		t.Fatalf("navigation core builds = %d after a subagent was added, want %d", got, builds+1)
	}

	if err := os.Remove(filepath.Join(h.stateDir, "sessions", otherID+".meta.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.past.Rebuild(); err != nil {
		t.Fatal(err)
	}
	h.read()
	if got := h.builds(); got != builds+2 {
		t.Fatalf("navigation core builds = %d after a subagent was removed, want %d", got, builds+2)
	}
}

// Deleting a subagent session removes its meta and rebuilds the index, which
// must notify navigation so the subagent's alias location goes gone.
func TestSessionDelete_SubagentInvalidatesNavigation(t *testing.T) {
	h := newRootSignalHub(t)
	if got := h.locationStatus(h.subID); got == "gone" {
		t.Fatalf("subagent location = %q before delete, want it aliased to its root", got)
	}
	builds := h.builds()

	if _, err := dispatchSessionDelete(t, h.web, appwire.SessionDeleteParams{Ref: "local:" + h.subID}); err != nil {
		t.Fatalf("delete subagent session: %v", err)
	}
	h.read()

	if got := h.builds(); got == builds {
		t.Fatal("deleting a subagent session did not rebuild navigation")
	}
	if got := h.locationStatus(h.subID); got != "gone" {
		t.Fatalf("subagent location = %q after delete, want gone", got)
	}
}

func TestProjectDelete_SubagentsInvalidateNavigation(t *testing.T) {
	h := newRootSignalHub(t)
	h.web.navigation.DrainPublications()

	if _, err := dispatchProjectDelete(t, h.web, appwire.ProjectDeleteParams{Key: h.project.ID, WorkingDir: h.project.CanonicalPath}); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	if len(h.web.navigation.DrainPublications()) == 0 {
		t.Fatal("deleting a project with a subagent emitted no navigation invalidation")
	}
	h.read()
	if got := h.locationStatus(h.subID); got != "gone" {
		t.Fatalf("subagent location = %q after its project was deleted, want gone", got)
	}
}

// wakePendingRows projects one live entry per wake source through the whole
// pipeline — live entry, tree, projection, wire — and returns the Live rows
// by session ID, after proving the section passes the hub's own schema.
func wakePendingRows(t *testing.T, live []hubcore.LiveEntry, now time.Time) map[string]hubapi.NavigationSessionSummary {
	t.Helper()
	metas := make([]schema.SessionMeta, 0, len(live))
	liveIDs := map[string]bool{}
	for _, entry := range live {
		liveIDs[entry.SessionID] = true
		metas = append(metas, schema.SessionMeta{ID: entry.SessionID, CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour), EnvInfo: schema.EnvironmentInfo{WorkingDir: "/projects/evener"}})
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Revision: 1, Tree: buildTreeAtResolved(metas, live, nil, now), Live: liveIDs})
	if err != nil {
		t.Fatal(err)
	}
	key := navigationResourceKey{Kind: navigationResourceLive, Limit: 50, Generation: "generation", Revision: 1}
	section := projection.LivePage(0, 50)
	snapshot, err := normalizeNavigationResource(key, section)
	if err != nil {
		t.Fatalf("live section rejected by the hub schema: %v", err)
	}
	if err := validateNavigationResourceSnapshot(key, "generation", 1, snapshot); err != nil {
		t.Fatalf("live section rejected by the hub schema: %v", err)
	}
	rows := map[string]hubapi.NavigationSessionSummary{}
	for _, row := range section.Sessions {
		rows[row.SessionID] = row
	}
	if len(rows) != len(live) {
		t.Fatalf("rows = %d, want one per live entry (%d)", len(rows), len(live))
	}
	return rows
}

// TestNavigationRowsCarryWakePending: the wire row carries the session's wake
// fact for every wake source — a running job, the subagent tally, an ordinary
// subagent represented only by RunningSubagentIDs/RunningSubagentStates, and
// an armed watch — beside its real State, so a working session carries it
// too. A row that owns nothing that can wake it omits the field, so an older
// client's row is byte-identical to what this hub produced before the field.
func TestNavigationRowsCarryWakePending(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	entry := func(id string, e hubcore.LiveEntry) hubcore.LiveEntry {
		e.SessionID = id
		if e.Status == "" {
			e.Status = appwire.ThreadStatusIdle
		}
		return e
	}
	runningJob := hubcore.LiveEntry{RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_shell", JobType: "shell", Status: "running"}}}
	rows := wakePendingRows(t, []hubcore.LiveEntry{
		entry("01JOB", runningJob),
		entry("01TALLY", hubcore.LiveEntry{Subagents: appwire.SubagentTally{Running: 1}}),
		entry("01CHILD", hubcore.LiveEntry{RunningSubagentIDs: []string{"01KID"}, RunningSubagentStates: map[string]string{"01KID": appwire.ThreadStatusActive}}),
		entry("01WATCH", hubcore.LiveEntry{Watches: []appwire.EvenerWatchInfo{{ID: "watch", Active: true}}}),
		entry("01WORKING", hubcore.LiveEntry{Status: appwire.ThreadStatusActive, RunningJobs: runningJob.RunningJobs}),
		entry("01QUIET", hubcore.LiveEntry{}),
		entry("01SPENT", hubcore.LiveEntry{Watches: []appwire.EvenerWatchInfo{{ID: "watch", Active: false}}}),
	}, now)
	for id, want := range map[string]bool{
		"01JOB":     true,
		"01TALLY":   true,
		"01CHILD":   true,
		"01WATCH":   true,
		"01WORKING": true,
		"01QUIET":   false,
		"01SPENT":   false,
	} {
		row, listed := rows[id]
		if !listed {
			t.Fatalf("session %s has no row", id)
		}
		if row.WakePending != want {
			t.Errorf("%s wake_pending = %v, want %v", id, row.WakePending, want)
		}
		raw, carried := navigationSummaryJSONFields(t, row)["wake_pending"]
		if want {
			if string(raw) != "true" {
				t.Errorf("%s wake_pending on the wire = %s, want true", id, raw)
			}
		} else if carried {
			t.Errorf("%s carries wake_pending %s on the wire, want the field omitted", id, raw)
		}
	}
}

// TestNavigationSessionDecodesRowsWithoutWakePending: the field is additive.
// A row an older hub produced — the same JSON this hub emitted before the
// field — still passes the hub's strict schema and decodes with the fact
// clear, and a row that carries it decodes it.
func TestNavigationSessionDecodesRowsWithoutWakePending(t *testing.T) {
	key := navigationResourceKey{Kind: navigationResourceLive}
	older := navigationSchemaSession("local:01OLD", "01OLD")
	raw, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, carried := fields["wake_pending"]; carried {
		t.Fatalf("a row without the fact carries wake_pending: %s", raw)
	}
	entity := hubapi.NavigationEntityRecord{Key: navigationEntityKey(key, "session", "01OLD"), Kind: "session", Value: raw}
	if _, _, err := validateNavigationEntity(key, nil, entity); err != nil {
		t.Fatalf("an older hub's row was refused: %v", err)
	}
	var decoded hubapi.NavigationSessionSummary
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.WakePending {
		t.Fatalf("a row without the fact decodes wake_pending = %v", decoded.WakePending)
	}

	armed := navigationSchemaSession("local:01ARMED", "01ARMED")
	armed.WakePending = true
	raw, err = json.Marshal(armed)
	if err != nil {
		t.Fatal(err)
	}
	entity = hubapi.NavigationEntityRecord{Key: navigationEntityKey(key, "session", "01ARMED"), Kind: "session", Value: raw}
	if _, _, err := validateNavigationEntity(key, nil, entity); err != nil {
		t.Fatalf("a row carrying the fact was refused: %v", err)
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.WakePending {
		t.Fatalf("a row carrying the fact decodes wake_pending = %v, want true", decoded.WakePending)
	}
}

// TestNavigationLivePageRanksWaitingWithWorking: a waiting row is in flight,
// so the hub's Live page order puts it on the same early page as the working
// rows. An older waiting session must not fall behind a newer idle one onto a
// later page.
func TestNavigationLivePageRanksWaitingWithWorking(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	meta := func(id string, updated time.Time) schema.SessionMeta {
		return schema.SessionMeta{
			ID:        id,
			CreatedAt: updated.Add(-time.Hour),
			UpdatedAt: updated,
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/projects/evener"},
		}
	}
	live := []hubcore.LiveEntry{
		{PID: 1, SessionID: "01WORK", Status: appwire.ThreadStatusActive},
		{PID: 2, SessionID: "01WAIT", Status: appwire.ThreadStatusIdle,
			RunningJobs: []appwire.EvenerJobInfo{{JobID: "job_shell", JobType: "shell", Status: "running"}}},
		{PID: 3, SessionID: "01IDLE", Status: appwire.ThreadStatusIdle},
	}
	metas := []schema.SessionMeta{
		meta("01WAIT", now.Add(-4*time.Hour)),
		meta("01WORK", now.Add(-time.Hour)),
		meta("01IDLE", now.Add(-30*time.Minute)),
	}
	liveIDs := map[string]bool{}
	for _, entry := range live {
		liveIDs[entry.SessionID] = true
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{
		GenerationID: "generation", Revision: 1,
		Tree: buildTreeAtResolved(metas, live, nil, now), Live: liveIDs,
	})
	if err != nil {
		t.Fatal(err)
	}
	first := projection.LivePage(0, 2)
	got := make([]string, 0, len(first.Sessions))
	for _, row := range first.Sessions {
		got = append(got, row.SessionID)
	}
	if strings.Join(got, ",") != "01WORK,01WAIT" {
		t.Fatalf("first Live page = %v, want [01WORK 01WAIT]", got)
	}
	second := projection.LivePage(2, 2)
	if len(second.Sessions) != 1 || second.Sessions[0].SessionID != "01IDLE" {
		t.Fatalf("second Live page = %+v, want only 01IDLE", second.Sessions)
	}
}

// watchListForCap builds n valid watch rows; the first inertCount are inactive.
func watchListForCap(n, inertCount int) []appwire.EvenerWatchInfo {
	watches := make([]appwire.EvenerWatchInfo, 0, n)
	for i := range n {
		watches = append(watches, appwire.EvenerWatchInfo{
			ID:        fmt.Sprintf("watch-%03d", i),
			Source:    "self",
			CreatedAt: "2026-09-12T10:00:00Z",
			Active:    i >= inertCount,
		})
	}
	return watches
}

func projectSessionWithWatches(t *testing.T, watches []appwire.EvenerWatchInfo) hubapi.NavigationSessionSummary {
	t.Helper()
	project := hubcore.TreeProject{
		Key:  "project",
		Name: "project",
		Current: []hubcore.TreeNode{{
			ID: "session-a", Title: "a", Kind: "session", State: "idle", Watches: watches,
		}},
	}
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "generation", Tree: hubcore.Tree{Projects: []hubcore.TreeProject{project}}})
	if err != nil {
		t.Fatal(err)
	}
	resource, ok := projection.Project("", "project", "")
	if !ok {
		t.Fatal("project missing")
	}
	if len(resource.Current.Sessions) != 1 {
		t.Fatalf("sessions = %+v, want one", resource.Current.Sessions)
	}
	return resource.Current.Sessions[0]
}

// Own-session counts do not depend on watch detail validity or a row cap.
func TestNavigationOwnWatchCounts(t *testing.T) {
	for _, n := range []int{0, 1, 32, 40, 2000} {
		watches := watchListForCap(n, n/3)
		if n > 0 {
			watches[0].CreatedAt = "invalid"
			watches[0].ID = ""
		}
		row := projectSessionWithWatches(t, watches)
		if row.WatchCount != n || row.ArmedWatchCount != n-n/3 {
			t.Fatalf("n=%d counts=%d/%d", n, row.WatchCount, row.ArmedWatchCount)
		}
		if !navigationSessionValueValid(row) {
			t.Fatal("compact counts poisoned by detail")
		}
	}
}

func TestNavigationLocationCountsSelectedSessionOnly(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	metas := []schema.SessionMeta{
		{ID: "original", CreatedAt: now, UpdatedAt: now, ForkLabel: "before edit"},
		{ID: "parent", CreatedAt: now, UpdatedAt: now, ParentSessionID: "original"},
	}
	live := []hubcore.LiveEntry{
		{PID: 1, SessionID: "parent", Status: appwire.ThreadStatusIdle},
		{PID: 2, SessionID: "original", Status: appwire.ThreadStatusIdle, Watches: watchListForCap(40, 12)},
	}
	tree := buildTreeAtResolved(metas, live, nil, now)
	projection, err := buildNavigationProjection(t.Context(), navigationBuildInputs{GenerationID: "g", Tree: tree})
	if err != nil {
		t.Fatal(err)
	}
	rows := projection.LivePage(0, 50).Sessions
	if len(rows) != 1 || rows[0].SessionID != "parent" || rows[0].WatchCount != 0 || len(rows[0].Children) != 0 {
		t.Fatalf("global rows=%+v", rows)
	}
	location, ok := projection.Location("local:original")
	if !ok || location.Session == nil || location.TopLevel || location.TopLevelRef != "local:parent" {
		t.Fatalf("location=%+v found=%v", location, ok)
	}
	if location.Session.WatchCount != 40 || location.Session.ArmedWatchCount != 28 || len(location.Session.Children) != 0 {
		t.Fatalf("selected session=%+v", location.Session)
	}
}
