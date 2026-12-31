package hub

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// snapshotWakeFixture wires the shared harness for tests that drive
// runHubAttention directly: a hub server with its own inputs counter, an
// archive store, a silent attention watcher, and a fresh gate. snapshot
// supplies the injected navigation snapshot; it defaults to an empty one.
type snapshotWakeFixture struct {
	web      *WebServer
	archive  *hubcore.ArchiveStore
	watcher  *hubcore.AttentionWatcher
	inputs   *hubcore.InputsVersion
	gate     *wakeRevisionGate
	builds   int
	snapshot func() navigationSnapshot
}

func newSnapshotWakeFixture(t *testing.T) *snapshotWakeFixture {
	t.Helper()
	f := &snapshotWakeFixture{
		inputs:   &hubcore.InputsVersion{},
		gate:     &wakeRevisionGate{},
		snapshot: func() navigationSnapshot { return navigationSnapshot{} },
	}
	oldInputs := hubNavigationInputs
	hubNavigationInputs = func(*WebServer, context.Context) navigationSnapshot {
		f.builds++
		return f.snapshot()
	}
	t.Cleanup(func() { hubNavigationInputs = oldInputs })
	server, web := newHubRPCTestServerWithWeb(t, testWebConfig(t, hubcore.WebConfig{Inputs: f.inputs}))
	t.Cleanup(server.Close)
	f.web = web
	f.archive = newArchiveDecisionStore(t)
	f.watcher = hubcore.NewAttentionWatcher(func(appwire.AttentionChangedPayload) {})
	return f
}

// run drives one snapshot wake.
func (f *snapshotWakeFixture) run(t *testing.T) {
	t.Helper()
	runHubAttention(t.Context(), f.web, f.archive, f.watcher, f.gate)
}

// The wake rebuilds only when the navigation source revision moved. Every
// hub store the snapshot reads bumps that revision (roster, past, archive,
// favorite, remote cache), so a wake on an unchanged revision would rebuild
// the same snapshot the last completed wake already published: the idle tick
// replays instead.
func TestSnapshotWakeRebuildsOnlyWhenInputsChange(t *testing.T) {
	f := newSnapshotWakeFixture(t)

	f.run(t)
	if f.builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", f.builds)
	}
	f.run(t)
	if f.builds != 1 {
		t.Fatalf("wake on unchanged inputs built %d snapshots, want 1", f.builds)
	}
	f.inputs.Bump()
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("wake after an inputs bump built %d snapshots, want 2", f.builds)
	}
}

// A replayed wake still publishes the broker's last view: the broker confirms
// a disappeared row on its second publish of the absence
// (attention_subscriptions.go), so a wake that skipped the rebuild must
// republish, or a departed session never leaves a Manager subscriber's view
// on an otherwise idle hub.
func TestSnapshotWakeSkippedTickStillConfirmsDisappearedRosterRows(t *testing.T) {
	worker := hubcore.LiveEntry{
		Entry:     rendezvous.Entry{WorkspaceRef: "local:worker", SessionID: "worker"},
		SessionID: "worker", Status: "awaiting", PendingAsk: true,
	}
	f := newSnapshotWakeFixture(t)
	f.snapshot = func() navigationSnapshot {
		return navigationSnapshot{live: []hubcore.LiveEntry{worker}}
	}

	f.run(t)
	sub, err := f.web.navigation.roster.Subscribe(appwire.ManagerView{Ref: "local:manager", Manager: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Cancel()
	initial := testwait.Receive(t, "the initial roster snapshot", sub.Updates)
	if !initial.Initial || len(initial.Events) != 1 || initial.Events[0].Ref != "local:worker" {
		t.Fatalf("initial roster snapshot = %+v, want one local:worker row", initial)
	}

	// The worker's departure is the one change: the poke-shaped wake that
	// follows it publishes the absence once, which only marks the row
	// missing.
	f.inputs.Bump()
	f.snapshot = func() navigationSnapshot { return navigationSnapshot{} }
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("departure wake built %d snapshots, want 2", f.builds)
	}
	select {
	case update := <-sub.Updates:
		t.Fatalf("first absence publish already confirmed disappearance: %+v", update)
	default:
	}

	// The tick after has an unchanged revision: it must replay without
	// rebuilding and still republish, which is what confirms the
	// disappearance.
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("unchanged wake built %d snapshots, want the departure wake's 2", f.builds)
	}
	update := testwait.Receive(t, "the replayed wake's confirmation of the worker's disappearance", sub.Updates)
	disappeared := false
	for _, event := range update.Events {
		if event.Ref == "local:worker" && event.Kind == "disappeared" {
			disappeared = true
		}
	}
	if !disappeared {
		t.Fatalf("replayed wake's republish = %+v, want a local:worker disappeared event", update)
	}
}

// Project identity is resolved from the filesystem, and no hub store bumps
// when a checkout moves under a live session: the retained resolution is the
// only wake input that can drift on an unchanged revision. A replayed wake
// re-resolves it and rebuilds when it moved.
func TestSnapshotWakeRebuildsWhenProjectIdentityDrifts(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	metas := []schema.SessionMeta{{ID: "s", EnvInfo: schema.EnvironmentInfo{WorkingDir: dir}}}
	f := newSnapshotWakeFixture(t)
	resolved := f.web.cfg.ProjectMapCache.ResolveProjectMap(metas, nil)
	if len(resolved) == 0 {
		t.Fatal("fixture directory did not resolve to a project identity")
	}
	f.snapshot = func() navigationSnapshot {
		return navigationSnapshot{metas: metas, resolvedProjects: resolved}
	}

	f.run(t)
	if f.builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", f.builds)
	}
	// The checkout the session records is deleted, so fresh resolution
	// fails where the completed wake's retained one succeeded.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("wake after identity drift built %d snapshots, want 2", f.builds)
	}
}

// Live filesystem drift shapes — symlink retarget, worktree pointer rewrite,
// and pruned admin directory — must invalidate an unchanged-revision wake so
// the next tick rebuilds from fresh project identity.
func TestSnapshotWakeRebuildsWhenLiveCheckoutMoves(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, base string) (cwd string, mutate func(t *testing.T))
	}{
		{
			name: "symlink retarget",
			setup: func(t *testing.T, base string) (string, func(t *testing.T)) {
				t.Helper()
				repoA := filepath.Join(base, "repo-a")
				repoB := filepath.Join(base, "repo-b")
				for _, r := range []string{repoA, repoB} {
					if err := os.MkdirAll(filepath.Join(r, ".git"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				link := filepath.Join(base, "link")
				if err := os.Symlink(repoA, link); err != nil {
					t.Fatal(err)
				}
				return link, func(t *testing.T) {
					t.Helper()
					if err := os.Remove(link); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(repoB, link); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "worktree pointer rewrite",
			setup: func(t *testing.T, base string) (string, func(t *testing.T)) {
				t.Helper()
				repoA := filepath.Join(base, "wt-repo-a")
				repoB := filepath.Join(base, "wt-repo-b")
				lane := filepath.Join(base, "wt-lane")
				for _, r := range []string{repoA, repoB} {
					if err := os.MkdirAll(filepath.Join(r, ".git", "worktrees", "w1"), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.MkdirAll(lane, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+filepath.Join(repoA, ".git", "worktrees", "w1")+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return lane, func(t *testing.T) {
					t.Helper()
					if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+filepath.Join(repoB, ".git", "worktrees", "w1")+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "worktree admin dir pruned",
			setup: func(t *testing.T, base string) (string, func(t *testing.T)) {
				t.Helper()
				repo := filepath.Join(base, "prune-repo")
				admin := filepath.Join(repo, ".git", "worktrees", "w1")
				lane := filepath.Join(base, "prune-lane")
				if err := os.MkdirAll(admin, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(lane, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+admin+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return lane, func(t *testing.T) {
					t.Helper()
					if err := os.RemoveAll(admin); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cwd, mutate := tc.setup(t, t.TempDir())
			live := []hubcore.LiveEntry{{
				Entry:     rendezvous.Entry{WorkspaceRef: "local:s", SessionID: "s", WorkingDir: cwd},
				SessionID: "s",
			}}
			f := newSnapshotWakeFixture(t)
			resolved := f.web.cfg.ProjectMapCache.ResolveProjectMap(nil, live)
			if len(resolved) == 0 {
				t.Fatalf("fixture %q did not resolve to a project identity", cwd)
			}
			f.snapshot = func() navigationSnapshot {
				return navigationSnapshot{live: live, resolvedLive: live, resolvedProjects: resolved}
			}

			f.run(t)
			if f.builds != 1 {
				t.Fatalf("first wake built %d snapshots, want 1", f.builds)
			}
			f.run(t)
			if f.builds != 1 {
				t.Fatalf("unchanged wake built %d snapshots, want 1", f.builds)
			}
			mutate(t)
			f.run(t)
			if f.builds != 2 {
				t.Fatalf("wake after %s built %d snapshots, want 2", tc.name, f.builds)
			}
		})
	}
}

// Two hosts can report sessions at the same working directory with different
// canonical projects, and the capture's project merge picks one identity for
// the shared path. The drift probe must re-run the resolution over the rows
// as the resolver saw them — each host's own report — or it would compare
// the merged winner against the original report and rebuild every tick on
// inputs that never changed.
func TestSnapshotWakeReplaysWhenRemoteHostsShareAWorkingDir(t *testing.T) {
	overlap := "/work/two-hosts-same-path"
	threads := []appwire.Thread{
		{ID: "shared-a", SessionID: "shared-a", Source: "host-a", CWD: overlap, ProjectID: "pzzz-0123456789", ProjectPath: "/work/roots/host-a", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
		{ID: "shared-b", SessionID: "shared-b", Source: "host-b", CWD: overlap, ProjectID: "paaa-abcdefghij", ProjectPath: "/work/roots/host-b", Status: appwire.ThreadStatus{Type: appwire.ThreadStatusActive}},
	}
	cache := &hubcore.RemoteThreadCache{}
	cache.Store(remoteThreadSnapshotForTest(threads, true), nil)

	inputs := &hubcore.InputsVersion{}
	server, web := newHubRPCTestServerWithWeb(t, testWebConfig(t, hubcore.WebConfig{Inputs: inputs, RemoteThreadCache: cache}))
	defer server.Close()
	builds := 0
	oldInputs := hubNavigationInputs
	hubNavigationInputs = func(w *WebServer, ctx context.Context) navigationSnapshot {
		builds++
		return oldInputs(w, ctx)
	}
	t.Cleanup(func() { hubNavigationInputs = oldInputs })
	archive := newArchiveDecisionStore(t)
	watcher := hubcore.NewAttentionWatcher(func(appwire.AttentionChangedPayload) {})
	gate := &wakeRevisionGate{}

	runHubAttention(t.Context(), web, archive, watcher, gate)
	if builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", builds)
	}
	runHubAttention(t.Context(), web, archive, watcher, gate)
	if builds != 1 {
		t.Fatalf("wake with unchanged inputs built %d snapshots, want the first wake's 1", builds)
	}
}

// The wake's archive reconcile is a write. A failed decisions read or
// unarchive write must not settle the gate, or the unarchive the failure
// dropped would never happen: unchanged ticks would skip the reconcile
// forever. The next wake re-runs it, as the ungated wake did.
func TestSnapshotWakeRetriesWhenArchiveReconcileFails(t *testing.T) {
	f := newSnapshotWakeFixture(t)
	brokenDB := filepath.Join(t.TempDir(), "index.db-is-a-directory")
	if err := os.MkdirAll(brokenDB, 0o755); err != nil {
		t.Fatal(err)
	}
	broken := hubcore.NewArchiveStore(brokenDB)

	f.run(t)
	if f.builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", f.builds)
	}
	// The reconcile and the decisions read both fail against the broken
	// store: the wake still publishes what it derived, but must leave the
	// gate unsettled.
	f.inputs.Bump()
	runHubAttention(t.Context(), f.web, broken, f.watcher, f.gate)
	if f.builds != 2 {
		t.Fatalf("degraded wake built %d snapshots, want 2", f.builds)
	}
	f.run(t)
	if f.builds != 3 {
		t.Fatalf("wake after a failed reconcile built %d snapshots, want 3: the failed reconcile must not settle the gate", f.builds)
	}
	// A healthy reconcile settles the gate again.
	f.run(t)
	if f.builds != 3 {
		t.Fatalf("wake after a healthy reconcile built %d snapshots, want the previous wake's 3", f.builds)
	}
}

// A failed unarchive write must not settle the gate either: the decision the
// write would have cleared stays in force, so the next wake must re-run the
// reconcile rather than replay past it. Reads stay healthy throughout — a
// second connection holding the WAL writer lock fails only the store's write,
// while its decision reads still see the archived row.
func TestSnapshotWakeRetriesWhenTheUnarchiveWriteFails(t *testing.T) {
	decided := time.Date(2026, 8, 19, 16, 51, 56, 0, time.UTC)
	// An eligible session: created after the decision, resolving into the
	// archived project. Its directory does not exist locally, so the
	// identity rides the state-dir fallback the way a real capture of a
	// moved checkout would, on both of a capture's path maps.
	snapshot := navigationSnapshot{
		metas: []schema.SessionMeta{{
			ID:        "s-new",
			CreatedAt: decided.Add(time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/proj"},
		}},
		projects:      map[string]identifier.Project{"/work/proj": {ID: "p"}},
		localProjects: map[string]identifier.Project{"/work/proj": {ID: "p"}},
	}
	dbPath := filepath.Join(t.TempDir(), "index.db")
	archive := closeOnCleanup(t, hubcore.NewArchiveStore(dbPath))
	project := archiveProject(t, archive, "", decided)

	f := newSnapshotWakeFixture(t)
	f.snapshot = func() navigationSnapshot { return snapshot }

	// Hold the WAL writer lock from a second connection: reads proceed, the
	// store's unarchive UPDATE fails after its busy timeout.
	blocker, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(100)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { blocker.Close() })
	tx, err := blocker.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS _writer_block(x)`); err != nil {
		t.Fatal(err)
	}

	runHubAttention(t.Context(), f.web, archive, f.watcher, f.gate)
	if f.builds != 1 {
		t.Fatalf("blocked wake built %d snapshots, want 1", f.builds)
	}
	// Writes are restored with no change to the input revision: the next
	// wake must re-run the reconcile and clear the archived decision.
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	runHubAttention(t.Context(), f.web, archive, f.watcher, f.gate)
	if f.builds != 2 {
		t.Fatalf("wake after the failed write built %d snapshots, want 2: a failed unarchive write must not settle the gate", f.builds)
	}
	assertProjectUnarchived(t, archive, project)
}

// One unreadable session must not block the reconcile's other work: the
// per-session state-dir read is retried next wake (the error keeps the gate
// unsettled), while healthy sessions in other archived projects still get
// their unarchive writes this wake.
func TestSnapshotWakeReconcileContinuesPastAnUnreadableSession(t *testing.T) {
	decided := time.Date(2026, 8, 19, 16, 51, 56, 0, time.UTC)
	// A live session in archived project p1 whose state directory is
	// unreadable, and a new past session in archived project p2.
	snapshot := navigationSnapshot{
		metas: []schema.SessionMeta{{
			ID:        "s2-new",
			CreatedAt: decided.Add(time.Hour),
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/p2"},
		}},
		live: []hubcore.LiveEntry{{
			Entry:     rendezvous.Entry{SessionID: "s1-live", WorkingDir: "/work/p1", StateDir: "/no-such-state-dir"},
			SessionID: "s1-live", Status: "working",
			Project: identifier.Project{ID: "p1-0123456789"},
		}},
		projects: map[string]identifier.Project{
			"/work/p1": {ID: "p1-0123456789"},
			"/work/p2": {ID: "p2-0123456789"},
		},
		localProjects: map[string]identifier.Project{
			"/work/p1": {ID: "p1-0123456789"},
			"/work/p2": {ID: "p2-0123456789"},
		},
	}
	f := newSnapshotWakeFixture(t)
	f.snapshot = func() navigationSnapshot { return snapshot }
	if err := f.archive.Set("", "project", "p1-0123456789", true, decided); err != nil {
		t.Fatal(err)
	}
	if err := f.archive.Set("", "project", "p2-0123456789", true, decided); err != nil {
		t.Fatal(err)
	}

	runHubAttention(t.Context(), f.web, f.archive, f.watcher, f.gate)
	if f.builds != 1 {
		t.Fatalf("first wake built %d snapshots, want 1", f.builds)
	}
	// The unreadable session keeps its own retry pending, but the healthy
	// project's unarchive must have landed this wake.
	decisions, err := f.archive.Decisions()
	if err != nil {
		t.Fatal(err)
	}
	if archived, ok := decisions[hubcore.ProjectDecisionKey("", "p2-0123456789")]; !ok || archived {
		t.Fatalf("healthy project's decision = (%t, present=%t), want the unarchive to have cleared it", archived, ok)
	}
}

// A wake whose ownership scan failed publishes what it could read but must
// not record its revision as settled: the failed rows would otherwise stay
// missing from the roster until some unrelated input changed. The next tick
// re-derives and self-heals, exactly as the ungated wake did.
func TestSnapshotWakeRetriesWhenOwnershipScanFailed(t *testing.T) {
	f := newSnapshotWakeFixture(t)
	f.snapshot = func() navigationSnapshot {
		return navigationSnapshot{ownershipErr: errors.New("ownership scan failed")}
	}

	f.run(t)
	if f.builds != 1 {
		t.Fatalf("degraded wake built %d snapshots, want 1", f.builds)
	}
	f.run(t)
	if f.builds != 2 {
		t.Fatalf("wake after a degraded scan built %d snapshots, want 2: the failed scan must not settle the gate", f.builds)
	}
	// Once a scan succeeds, the wake settles again.
	f.snapshot = func() navigationSnapshot { return navigationSnapshot{} }
	f.run(t)
	f.run(t)
	if f.builds != 3 {
		t.Fatalf("wakes after a healthy scan built %d snapshots, want 3", f.builds)
	}
}
