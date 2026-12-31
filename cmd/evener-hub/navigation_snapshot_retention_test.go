package hub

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

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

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
			// The live and historical tiers must partition both the input dirs
			// and resolved map with no overlap and no dropped entries.
			combined := make(map[string]identifier.Project, len(gate.liveResolved)+len(gate.historicalResolved))
			maps.Copy(combined, gate.liveResolved)
			maps.Copy(combined, gate.historicalResolved)
			if len(combined) != len(gate.liveResolved)+len(gate.historicalResolved) || !maps.Equal(combined, resolved) {
				t.Fatalf("partitioned resolved maps do not disjointly cover direct resolution: live=%v historical=%v direct=%v",
					gate.liveResolved, gate.historicalResolved, resolved)
			}
			for _, d := range gate.liveInputs.Dirs {
				if slices.Contains(gate.historicalInputs.Dirs, d) {
					t.Fatalf("dir %q appears in both live and historical tiers", d)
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
					t.Fatalf("%s: replay = %t, want %t (direct resolution drift = %t)\nlive inputs: %+v\nhistorical inputs: %+v\nwake resolution: %+v\nlive resolution: %+v\nhistorical resolution: %+v\nfresh resolution: %+v",
						label, got, want, direct(),
						gate.liveInputs, gate.historicalInputs, resolved,
						web.cfg.ProjectMapCache.ResolveProjectMapInputs(gate.liveInputs),
						web.cfg.ProjectMapCache.ResolveProjectMapInputs(gate.historicalInputs),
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
